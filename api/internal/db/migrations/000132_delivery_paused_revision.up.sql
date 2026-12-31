-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The decision on a paused revision (slice 3 of the operator plan, section R4: a pause that
-- completed keeps the desired revision with the operational state Paused).
--
-- A revision is paused when its snapshot pauses a workload: a ScaledObject carrying
-- autoscaling.keda.sh/paused-replicas (pkg/cellapi.PausedReplicasAnnotation). The renderer
-- pauses every workload of the environment or none. delivery_snapshot_paused reads it from
-- the snapshot the revision recorded, so the pause of a revision has no record apart from
-- what the cell applies.
--
-- delivery_decide and delivery_fail_on_progress_deadline judged every required component
-- against Ready, so the cell's certified pause, reported Paused (pkg/cellapi
-- ComponentStatePaused), was a negative observation and a pause could never be activated.
-- Each now judges against the state its revision wants: Paused for a paused revision, Ready
-- for any other. A component of a paused revision reported Ready is negative, as a component
-- of a running revision reported Paused stays.
-- replaces function delivery_decide from delivery_remove_app
-- replaces function delivery_fail_on_progress_deadline from delivery_progress_deadline_fail
BEGIN;

DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_operations, delivery_revisions IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'delivery_paused_revision could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- delivery_snapshot_paused reports whether a revision's snapshot pauses its workloads.
CREATE FUNCTION delivery_snapshot_paused(p_snapshot BYTEA) RETURNS BOOLEAN
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT EXISTS (
        SELECT 1 FROM jsonb_array_elements(convert_from(p_snapshot, 'UTF8')::jsonb -> 'objects') e(o)
        WHERE o->'manifest'->>'kind' = 'ScaledObject'
          AND o->'manifest'->'metadata'->'annotations' ? 'autoscaling.keda.sh/paused-replicas')
$$;

CREATE OR REPLACE FUNCTION delivery_decide(p_environment_uid UUID, p_request_id UUID)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    q   public.delivery_certification_requests;
    rev public.delivery_revisions;
    st  public.delivery_cell_states;
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    required TEXT[];
    want TEXT;
    bad TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_decide');
    IF num_nulls(p_environment_uid, p_request_id) > 0 THEN
        RAISE EXCEPTION 'delivery_decide takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no decision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO q FROM public.delivery_certification_requests c
    WHERE c.request_id = p_request_id AND c.environment_uid = p_environment_uid
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'certification request % is unknown to environment %', p_request_id, p_environment_uid
            USING ERRCODE = 'LD034';
    END IF;
    IF env.inflight_operation_id IS NULL THEN
        RETURN QUERY SELECT 'stale'::text, q.operation_id, q.revision, 'no operation is in flight'::text;
        RETURN;
    END IF;
    IF env.inflight_operation_id <> q.operation_id THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            format('operation %s is in flight', env.inflight_operation_id);
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = q.environment_uid AND r.revision = q.revision;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = q.environment_uid AND s.cell_id = q.cell_id
    FOR UPDATE;
    -- The cell's row is held while the decision judges it: a message of the cell still
    -- uncommitted is waited for, not read around (#1518), and the cell's clock is the
    -- highest instant its row recorded, so a clock that steps back does not shorten a
    -- silence (#1517).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = q.cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, q.operation_id, q.revision,
            format('cell %s is not observed', q.cell_id);
        RETURN;
    END IF;
    IF q.observation_session <> obs.observation_session THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            format('the request is of observation session %s, the cell is in %s', q.observation_session, obs.observation_session);
        RETURN;
    END IF;
    IF now_ > q.valid_until THEN
        RETURN QUERY SELECT 'expired'::text, q.operation_id, q.revision,
            format('the request was valid until %s', q.valid_until);
        RETURN;
    END IF;
    IF st.status_uid IS NULL THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision, 'no status of the revision'::text;
        RETURN;
    END IF;
    IF st.status_session IS DISTINCT FROM obs.observation_session THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            'the latest status is not of the current observation session'::text;
        RETURN;
    END IF;
    -- The environment's latest word in the session is a status of the operation: an
    -- unavailable report after it, or a status counted for another operation or session,
    -- leaves the environment unobserved until a status of the operation counts again
    -- (the progress deadline's decidable predicate).
    IF st.progress_counted_at IS NULL OR st.progress_counted_session IS DISTINCT FROM obs.observation_session
       OR st.progress_operation_id IS DISTINCT FROM q.operation_id THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, q.operation_id, q.revision,
            format('environment %s has no status of the operation counted in the session since its last report', q.environment_uid);
        RETURN;
    END IF;
    IF st.status_base_version < q.status_version THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision,
            'the latest status was accepted before the request'::text;
        RETURN;
    END IF;
    IF st.status_uid <> st.acked_resource_uid THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision,
            format('the latest status is of release %s, the acknowledgement read back %s', st.status_uid, st.acked_resource_uid);
        RETURN;
    END IF;
    required := public.delivery_required_components(rev.snapshot);
    -- A paused revision's components are positive Paused, every other revision's Ready
    -- (migration delivery_paused_revision): a component of a paused revision reported Ready
    -- still runs, and one of a running revision reported Paused does not serve.
    want := CASE WHEN public.delivery_snapshot_paused(rev.snapshot) THEN 'Paused' ELSE 'Ready' END;
    -- A component of the revision reported for its intent and not Ready is a negative
    -- observation: it holds the activation back whatever else is missing.
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> want
      AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
      AND (c->>'generation')::bigint = st.status_generation
    ORDER BY c->>'name' LIMIT 1;
    IF bad IS NOT NULL THEN
        RETURN QUERY SELECT 'negative'::text, q.operation_id, q.revision, bad;
        RETURN;
    END IF;
    SELECT format('component %s is not reported for the revision', n) INTO bad
    FROM unnest(required) n
    WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                      WHERE c->>'name' = n
                        AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
                        AND (c->>'generation')::bigint = st.status_generation)
    ORDER BY n LIMIT 1;
    IF bad IS NULL THEN
        SELECT format('component %s is not one of the revision', c->>'name') INTO bad
        FROM jsonb_array_elements(st.status_components) e(c)
        WHERE NOT (c->>'name' = ANY (required))
        ORDER BY c->>'name' LIMIT 1;
    END IF;
    -- An empty revision is the removal of the environment's last app, and only that.
    IF bad IS NULL AND cardinality(required) = 0 AND env.inflight_operation_kind IS DISTINCT FROM 'remove_app' THEN
        bad := 'the revision has no component';
    END IF;
    IF bad IS NULL AND NOT (st.status_ready AND st.status_observed_generation = st.status_generation) THEN
        bad := 'the release is not Ready at its generation';
    END IF;
    IF bad IS NOT NULL THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision, bad;
        RETURN;
    END IF;
    UPDATE public.delivery_certification_requests c SET closed_at = now_ WHERE c.request_id = q.request_id;
    PERFORM public.delivery_finish_operation(env.tenant_id, env.environment_uid, q.operation_id, q.revision,
        'succeeded', '', '');
    RETURN QUERY SELECT 'activated'::text, q.operation_id, q.revision, ''::text;
END
$$;

CREATE OR REPLACE FUNCTION delivery_fail_on_progress_deadline(p_environment_uid UUID, p_operation_id UUID,
    p_progress_budget_seconds FLOAT8)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env  public.delivery_environments;
    op   public.delivery_operations;
    rev  public.delivery_revisions;
    st   public.delivery_cell_states;
    obs  public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    budget INTERVAL;
    required TEXT[];
    want TEXT;
    bad  TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_on_progress_deadline');
    IF num_nulls(p_environment_uid, p_operation_id, p_progress_budget_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_on_progress_deadline takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF NOT (p_progress_budget_seconds > 0 AND p_progress_budget_seconds <= 86400) THEN
        RAISE EXCEPTION 'delivery_fail_on_progress_deadline: a budget of % s is not above 0 and at most 86400', p_progress_budget_seconds
            USING ERRCODE = 'LD006';
    END IF;
    budget := make_interval(secs => p_progress_budget_seconds);
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no decision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    -- A pending operation has no deadline running: it has not started.
    IF op.state = 'pending' THEN
        RETURN QUERY SELECT 'superseded'::text, op.operation_id, NULL::bigint,
            format('the operation waits behind %s', COALESCE(env.inflight_operation_id::text, 'no operation'));
        RETURN;
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
    -- The environment's cell, the one the progress deadline is counted in (000105).
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = env.environment_uid AND s.cell_id = env.cell_id
    FOR UPDATE;
    -- The cell's row is held while the deadline is judged, as delivery_decide holds it: a
    -- report still uncommitted is waited for, and the cell's clock never goes back (#1517,
    -- #1518).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = env.cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('cell %s is not observed', env.cell_id);
        RETURN;
    END IF;
    -- The progress deadline's decidable predicate (000105, DeliveryProgressDeadline): the
    -- environment's latest word in the session is a status of this operation.
    IF st.environment_uid IS NULL OR st.progress_counted_at IS NULL
       OR st.progress_counted_session IS DISTINCT FROM obs.observation_session
       OR st.progress_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('environment %s has no status of the operation counted in the session since its last report', op.environment_uid);
        RETURN;
    END IF;
    -- The status judged is of the current session too, as delivery_decide reads it: a
    -- status of a replaced session never fails the operation; it leaves the environment
    -- unobserved until the current session reports again.
    IF st.status_session IS DISTINCT FROM obs.observation_session THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            'the latest status is not of the current observation session'::text;
        RETURN;
    END IF;
    IF st.progress_consumed < budget THEN
        RETURN QUERY SELECT 'within_deadline'::text, op.operation_id, op.revision,
            format('%s of the %s budget counted', st.progress_consumed, budget);
        RETURN;
    END IF;
    -- The diagnosis the CLI shows: the first component of the revision the cell reported not
    -- Ready for it, as delivery_decide reads a negative observation.
    required := public.delivery_required_components(rev.snapshot);
    -- A paused revision's components are positive Paused, every other revision's Ready
    -- (migration delivery_paused_revision): a component of a paused revision reported Ready
    -- still runs, and one of a running revision reported Paused does not serve.
    want := CASE WHEN public.delivery_snapshot_paused(rev.snapshot) THEN 'Paused' ELSE 'Ready' END;
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> want
      AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
      AND (c->>'generation')::bigint = st.status_generation
    ORDER BY c->>'name' LIMIT 1;
    -- A revision the latest status shows Ready is the activation's to decide: its time ran
    -- on while the activator asked for a certification, not while the components failed to
    -- come up. Every required component reported Ready for the revision at the status's
    -- generation, no component outside the revision, the release Ready at that generation,
    -- and the status of the release the acknowledgement read back: what delivery_decide
    -- certifies, but for the request.
    IF bad IS NULL AND cardinality(required) > 0
       AND st.status_uid IS NOT DISTINCT FROM st.acked_resource_uid
       AND st.status_ready AND st.status_observed_generation = st.status_generation
       AND NOT EXISTS (SELECT 1 FROM unnest(required) n
                       WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                                         WHERE c->>'name' = n AND c->>'state' = want
                                           AND (c->>'epoch')::bigint = rev.placement_epoch
                                           AND (c->>'revision')::bigint = rev.revision
                                           AND (c->>'generation')::bigint = st.status_generation))
       AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                       WHERE NOT (c->>'name' = ANY (required))) THEN
        RETURN QUERY SELECT 'ready'::text, op.operation_id, op.revision,
            'the latest status shows every component of the revision Ready: the activation decides'::text;
        RETURN;
    END IF;
    bad := format('the progress deadline of %s ran out', budget) || COALESCE('; ' || bad, '');
    PERFORM public.delivery_finish_operation(env.tenant_id, env.environment_uid, op.operation_id, op.revision,
        'failed', 'PROGRESS_DEADLINE_EXCEEDED', left(bad, 1024));
    RETURN QUERY SELECT 'failed'::text, op.operation_id, op.revision, left(bad, 1024);
END
$$;

COMMIT;
