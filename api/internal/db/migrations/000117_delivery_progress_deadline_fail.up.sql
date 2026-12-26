-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The failure of a delivery operation whose progress deadline ran out (plan sections 3.1 and
-- 4.5; formal/delivery/CellDeadlines.tla Fail, ActivationDecision.tla Fail).
--
-- delivery_fail_on_progress_deadline is the third outcome of the conditional step that ends
-- an operation, beside delivery_decide (activation) and delivery_cancel: it takes the
-- environment's row first, then the cell's state of the environment, then the cell's
-- observation, in delivery_decide's order, and ends the operation through
-- delivery_finish_operation in the caller's transaction. Only one of the three wins, and its
-- terminal is the operation's only one: deploy.failed or rollback.failed with reason code
-- PROGRESS_DEADLINE_EXCEEDED.
--
-- It fails the operation only on what the progress deadline counted under these locks: the
-- cell observed now, the environment's latest word in the cell's current session a status of
-- this operation, the time counted for this operation at least the budget, and that status
-- not showing the revision Ready (a slow activator does not fail a healthy revision). A deadline
-- is never judged on a cell that is not observed, and the time it was not observed is never
-- counted (000105).
--
-- Outcomes:
--   failed                   the operation ended now with deploy.failed or rollback.failed
--   within_deadline          the time counted is below the budget
--   ready                    the latest status shows the revision Ready: the activation decides
--   observation_unavailable  the cell or the environment is not observed for the operation
--   superseded               the operation is pending: it has not started
--   stale                    the operation is not in flight; the reason says how it ended
-- Errors as in 000092, 000106 and 000107: LD006 a NULL argument or a budget not above 0 and
-- at most 86400 seconds, LD001 an unknown environment, LD020 an environment in recovery,
-- LD030 an operation the environment does not know, LD007 a call beside another of the worker.

BEGIN;

CREATE FUNCTION delivery_fail_on_progress_deadline(p_environment_uid UUID, p_operation_id UUID,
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
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> 'Ready'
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
                                         WHERE c->>'name' = n AND c->>'state' = 'Ready'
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

REVOKE ALL ON FUNCTION delivery_fail_on_progress_deadline(UUID, UUID, FLOAT8) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_fail_on_progress_deadline(UUID, UUID, FLOAT8) TO loop_runtime_worker;

COMMIT;
