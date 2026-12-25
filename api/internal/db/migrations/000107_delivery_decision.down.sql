-- Takes back 000107: the certification requests, the decision and the cancellation go,
-- with the cells' clocks and the statuses' sessions, and the cell's functions get 000105's
-- bodies again. An operation the decision ended stays ended: its terminal is 000106's.
BEGIN;

-- As the up migration: the tables all at once, never waiting while holding part of them.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_revisions, delivery_commands, delivery_cell_states,
                delivery_cell_observations, delivery_certification_requests IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'the rollback of 000107 could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

DROP FUNCTION delivery_cancel(TEXT, UUID, UUID);
DROP FUNCTION delivery_decide(UUID, UUID);
DROP FUNCTION delivery_request_certification(UUID, FLOAT8);
ALTER TABLE delivery_revisions DROP CONSTRAINT delivery_revisions_component_bound;
DROP FUNCTION delivery_required_components(BYTEA);
DROP TABLE delivery_certification_requests;

CREATE OR REPLACE FUNCTION delivery_observe_cell(p_cell_id TEXT, p_session_id UUID, p_report_seq BIGINT,
    p_observation_timeout_seconds FLOAT8)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    silent BOOLEAN;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_observe_cell');
    IF num_nulls(p_cell_id, p_session_id, p_report_seq, p_observation_timeout_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_observe_cell takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_report_seq < 1 OR p_observation_timeout_seconds <= 0 OR p_observation_timeout_seconds > 86400 THEN
        RAISE EXCEPTION 'delivery_observe_cell: report % must be at least 1 and the timeout % s above 0 and at most a day',
            p_report_seq, p_observation_timeout_seconds USING ERRCODE = 'LD006';
    END IF;
    -- The cell's first report. Of two first reports at once one inserts, and the other
    -- waits for it and goes on below with the row it wrote.
    INSERT INTO public.delivery_cell_observations AS o (cell_id, session_id, observation_session,
        report_seq, session_first_seq, reported_at, seen_at, observation_timeout, updated_at)
    VALUES (p_cell_id, p_session_id, 1, p_report_seq, p_report_seq, clock_timestamp(), clock_timestamp(),
        make_interval(secs => p_observation_timeout_seconds), clock_timestamp())
    ON CONFLICT (cell_id) DO NOTHING
    RETURNING * INTO obs;
    IF FOUND THEN
        INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
        VALUES (p_cell_id, p_session_id, 1, obs.reported_at);
        RETURN 'opened';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    -- The cell's instants never go back: a clock behind the latest message reports at it.
    now_ := GREATEST(clock_timestamp(), obs.seen_at);
    silent := obs.seen_at < clock_timestamp() - obs.observation_timeout;
    IF obs.session_id = p_session_id THEN
        IF p_report_seq < obs.report_seq THEN
            RETURN 'stale';
        ELSIF p_report_seq = obs.report_seq THEN
            RETURN 'unchanged';
        END IF;
        UPDATE public.delivery_cell_observations o
        SET observation_session = CASE WHEN silent THEN o.observation_session + 1 ELSE o.observation_session END,
            observation_timeout = CASE WHEN silent THEN make_interval(secs => p_observation_timeout_seconds)
                ELSE o.observation_timeout END,
            session_first_seq = CASE WHEN silent THEN p_report_seq ELSE o.session_first_seq END,
            report_seq = p_report_seq, reported_at = now_, seen_at = now_,
            updated_at = clock_timestamp()
        WHERE o.cell_id = p_cell_id;
        IF silent THEN
            RETURN 'opened';
        END IF;
        RETURN 'taken';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_cell_observation_sessions s
               WHERE s.cell_id = p_cell_id AND s.session_id = p_session_id) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_observations o
    SET session_id = p_session_id, observation_session = o.observation_session + 1,
        session_first_seq = p_report_seq,
        observation_timeout = make_interval(secs => p_observation_timeout_seconds),
        report_seq = p_report_seq, reported_at = now_, seen_at = now_,
        updated_at = clock_timestamp()
    WHERE o.cell_id = p_cell_id;
    INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
    VALUES (p_cell_id, p_session_id, obs.observation_session + 1, now_);
    RETURN 'opened';
END
$$;

CREATE OR REPLACE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_version BIGINT,
    p_resource_uid TEXT, p_epoch BIGINT, p_revision BIGINT, p_generation BIGINT,
    p_observed_generation BIGINT, p_ready BOOLEAN, p_snapshot_digest TEXT,
    p_session_id UUID, p_report_seq BIGINT, p_components JSONB)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    st public.delivery_cell_states;
    obs public.delivery_cell_observations;
    op UUID;
    outcome TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_status');
    IF num_nulls(p_cell_id, p_environment_uid, p_version, p_resource_uid, p_epoch, p_revision,
                 p_generation, p_observed_generation, p_ready, p_snapshot_digest,
                 p_session_id, p_report_seq, p_components) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- Version 0 is what delivery_status_versions returns before the first acknowledgement;
    -- a status at it is stale, not malformed.
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_version < 0 OR p_epoch < 1
       OR p_revision < 1 OR p_generation < 1 OR p_observed_generation < 0
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' OR p_report_seq < 1
       OR jsonb_typeof(p_components) <> 'array' OR jsonb_array_length(p_components) > 64 THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID or one above 128 bytes, a version below 0, an epoch, revision or generation below 1, an observed generation below 0, a digest that is not hex SHA-256, a report below 1, or components that are not an array of at most 64'
            USING ERRCODE = 'LD006';
    END IF;
    -- Each component as the release's status holds it (operators/api/v1, ComponentStatus):
    -- the seven fields and no other, the names unique.
    IF EXISTS (SELECT 1 FROM jsonb_array_elements(p_components) e(c)
               WHERE NOT public.delivery_component_is_whole(c))
       OR (SELECT count(DISTINCT c->>'name') FROM jsonb_array_elements(p_components) e(c))
          <> jsonb_array_length(p_components) THEN
        RAISE EXCEPTION 'delivery_report_status: a component that is not the seven fields of a release component, or a repeated name'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND OR st.status_version <> p_version OR st.acked_revision <> p_revision THEN
        RETURN 'stale';
    END IF;
    -- As in 000103: the acknowledged command of (p_epoch, p_revision) holds the epoch and
    -- the manifests.
    IF NOT EXISTS (SELECT 1 FROM public.delivery_commands c
                   WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
                     AND c.placement_epoch = p_epoch AND c.revision = p_revision
                     AND c.kind = 'apply' AND c.state = 'acknowledged'
                     AND c.snapshot_digest = p_snapshot_digest) THEN
        RETURN 'stale';
    END IF;
    IF (st.status_uid, st.status_generation, st.status_observed_generation, st.status_ready,
        st.status_digest, st.status_components)
       IS NOT DISTINCT FROM
       (p_resource_uid, p_generation, p_observed_generation, p_ready, p_snapshot_digest, p_components) THEN
        outcome := 'unchanged';
    ELSE
        UPDATE public.delivery_cell_states s
        SET status_version = s.status_version + 1, status_uid = p_resource_uid, status_epoch = p_epoch,
            status_revision = p_revision, status_generation = p_generation,
            status_observed_generation = p_observed_generation, status_ready = p_ready,
            status_digest = p_snapshot_digest, status_components = p_components,
            status_received_at = clock_timestamp(), status_base_version = p_version,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
        outcome := 'accepted';
    END IF;

    -- The progress deadline. The status counts only in the session's latest report and
    -- while the cell is observed; it then keeps the cell observed. It counts for the
    -- operation in flight only when the cell acknowledged that operation's revision, and
    -- not in a report that said the environment could not be observed. It counts the time
    -- from the last report counted in the same session to this one; the first report of
    -- a session gets no credit, and the first status of an operation starts its slice at
    -- its own arrival, after the acknowledgement.
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    IF NOT FOUND OR obs.session_id <> p_session_id OR obs.report_seq <> p_report_seq
       OR obs.seen_at < clock_timestamp() - obs.observation_timeout THEN
        RETURN outcome;
    END IF;
    UPDATE public.delivery_cell_observations o
    SET seen_at = GREATEST(o.seen_at, clock_timestamp()), updated_at = clock_timestamp()
    WHERE o.cell_id = p_cell_id;
    IF st.unobservable_session = obs.observation_session AND st.unobservable_seq >= p_report_seq THEN
        RETURN outcome;
    END IF;
    SELECT e.inflight_operation_id INTO op FROM public.delivery_environments e
    JOIN public.delivery_revisions r ON r.environment_uid = e.environment_uid
        AND r.revision = st.acked_revision AND r.operation_id = e.inflight_operation_id
    WHERE e.environment_uid = p_environment_uid;
    IF op IS NULL THEN
        RETURN outcome;
    END IF;
    UPDATE public.delivery_cell_states s
    SET progress_consumed = CASE
            WHEN st.progress_operation_id IS DISTINCT FROM op THEN interval '0'
            -- After an unavailable report there is no instant: GREATEST skips the NULL, so
            -- nothing is added, and the slice starts at this report.
            WHEN st.progress_counted_session = obs.observation_session
            THEN st.progress_consumed + GREATEST(obs.reported_at - st.progress_counted_at, interval '0')
            ELSE st.progress_consumed END,
        progress_counted_at = CASE
            WHEN st.progress_operation_id IS DISTINCT FROM op THEN GREATEST(obs.reported_at, clock_timestamp())
            WHEN st.progress_counted_session = obs.observation_session
            THEN GREATEST(st.progress_counted_at, obs.reported_at)
            ELSE obs.reported_at END,
        progress_operation_id = op,
        progress_counted_session = obs.observation_session, progress_counted_seq = p_report_seq,
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN outcome;
END
$$;

CREATE OR REPLACE FUNCTION delivery_report_unobservable(p_cell_id TEXT, p_environment_uid UUID,
    p_session_id UUID, p_report_seq BIGINT, p_reason TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    st public.delivery_cell_states;
    obs public.delivery_cell_observations;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_unobservable');
    IF num_nulls(p_cell_id, p_environment_uid, p_session_id, p_report_seq, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_report_unobservable takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_report_seq < 1 OR p_reason NOT IN ('DUPLICATE_REGISTRATION',
            'APP_NAMESPACE_AMBIGUOUS', 'RELEASE_MISSING', 'READ_FAILED') THEN
        RAISE EXCEPTION 'delivery_report_unobservable: report % must be at least 1 and % a reason',
            p_report_seq, p_reason USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'stale';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    IF NOT FOUND OR obs.session_id <> p_session_id OR p_report_seq > obs.report_seq
       OR p_report_seq < obs.session_first_seq
       OR (st.progress_counted_session = obs.observation_session AND st.progress_counted_seq >= p_report_seq) THEN
        RETURN 'stale';
    END IF;
    IF p_report_seq = obs.report_seq AND obs.seen_at >= clock_timestamp() - obs.observation_timeout THEN
        UPDATE public.delivery_cell_observations o
        SET seen_at = GREATEST(o.seen_at, clock_timestamp()), updated_at = clock_timestamp()
        WHERE o.cell_id = p_cell_id;
    END IF;
    UPDATE public.delivery_cell_states s
    SET unobservable_session = obs.observation_session,
        unobservable_seq = CASE WHEN st.unobservable_session = obs.observation_session
            THEN GREATEST(st.unobservable_seq, p_report_seq) ELSE p_report_seq END,
        unobservable_reason = CASE WHEN st.unobservable_session = obs.observation_session
                AND st.unobservable_seq > p_report_seq THEN st.unobservable_reason ELSE p_reason END,
        progress_counted_at = NULL,
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'taken';
END
$$;

GRANT SELECT ON delivery_cell_states TO loop_runtime_worker;

ALTER TABLE delivery_cell_states DROP COLUMN status_session, DROP COLUMN evidence_session, DROP COLUMN evidence_seq;
ALTER TABLE delivery_cell_observations DROP CONSTRAINT delivery_cell_observations_clock,
    DROP COLUMN clock_high_water;

COMMIT;
