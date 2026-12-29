-- replaces function delivery_acknowledge_command from delivery_status_version
-- replaces function delivery_report_status from delivery_status_version

-- The cells' observation and the progress deadline of an environment's operation (#1094,
-- plan section 4.5; formal/delivery/CellDeadlines.tla).
--
-- Each pass of a cell agent's reporter opens a report of its observation session
-- (delivery_observe_cell; the model's Connect, and the instant a report is taken), and
-- every status of the pass names that report (delivery_report_status; Send and Deliver).
-- The database numbers the cell's observation sessions: a new session ID from the agent,
-- or a report after the cell stayed silent past the observation timeout, opens the next
-- one (Lose and Connect). Nothing counted in one session gives credit in the next.
--
-- The cell is observed (the model's avail) while the latest message of its session's
-- latest report, the report's opening or one of its statuses, is within the session's
-- observation timeout, by this database's clock. The timeout is the session's, set when it
-- opened, so every call and every reader judges the same session by the same timeout: a long pass that keeps reporting keeps the cell
-- observed. An environment of the cell is decidable only once the session carried the
-- environment's full status for the operation in flight (EnvObserved, CheckOpDecidable):
-- an environment the cell has not reported in the session, or last reported as
-- unobservable, holds back no other. "The cell's environments" are the ones it
-- acknowledged (delivery_cell_states), never the ones the API assigned to it and the cell
-- has not confirmed.
--
-- The progress deadline of the environment's operation in flight counts a slice of time
-- on a status that carries the environment in full (accepted or unchanged, not stale),
-- for the revision of that operation the cell acknowledged (CheckOp), only in the
-- session's latest report (CheckSeq), from the last report it counted in the same session
-- (NoRetroCredit), while the cell is observed (CheckSession). A report that the cell
-- cannot observe the environment ends the interval (ResetOnUnavailable). The instants of
-- a cell's reports never go back, even when the database's clock does, so no slice of
-- the clock is counted twice; a clock that steps back counts nothing until it passes
-- the latest instant again. The first slice of an operation starts when its status first
-- arrives, after the cell acknowledged it, never at a report opened before. A report
-- that the environment could not be observed holds it back for that report and every
-- earlier one: a full status of the same report counts nothing. The slice ends at the
-- report's instant, so the same report counted again adds nothing. The delivery deadline, before the acknowledgement, is not
-- counted yet (#1481).
BEGIN;

CREATE TABLE delivery_cell_observations (
    cell_id             TEXT        PRIMARY KEY REFERENCES cells(cell_id) ON DELETE RESTRICT,
    session_id          UUID        NOT NULL,
    -- The cell's observation sessions, counted from 1.
    observation_session BIGINT      NOT NULL CHECK (observation_session >= 1),
    report_seq          BIGINT      NOT NULL CHECK (report_seq >= 1),
    -- The report that opened the session: an earlier one is of a session already ended,
    -- even under the same session ID.
    session_first_seq   BIGINT      NOT NULL CHECK (session_first_seq >= 1),
    -- The instant the latest report was taken: the end of the slice its statuses count.
    reported_at         TIMESTAMPTZ NOT NULL,
    -- The latest message of the latest report: what keeps the cell observed.
    seen_at             TIMESTAMPTZ NOT NULL,
    -- The session's observation timeout, set when it opened.
    observation_timeout INTERVAL    NOT NULL CHECK (observation_timeout > interval '0'),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (seen_at >= reported_at AND session_first_seq <= report_seq)
);

-- Every session ID a cell's agent opened, so a report of an ended session is told from a
-- new one.
CREATE TABLE delivery_cell_observation_sessions (
    cell_id             TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    session_id          UUID        NOT NULL,
    observation_session BIGINT      NOT NULL CHECK (observation_session >= 1),
    opened_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cell_id, session_id)
);

ALTER TABLE delivery_cell_states
    -- The components of the status held, as the cell reported them: they go with it.
    ADD COLUMN status_components     JSONB,
    -- The last report that said the agent could not observe the environment.
    ADD COLUMN unobservable_session  BIGINT,
    ADD COLUMN unobservable_seq      BIGINT,
    ADD COLUMN unobservable_reason   TEXT,
    -- The progress deadline: the operation it counts for, the time consumed, the last
    -- report it counted, and the instant the interval it counts started; no instant once
    -- a report that the environment could not be observed ended the interval, while the
    -- last report counted stays.
    ADD COLUMN progress_operation_id UUID,
    ADD COLUMN progress_consumed     INTERVAL NOT NULL DEFAULT interval '0',
    ADD COLUMN progress_counted_session BIGINT,
    ADD COLUMN progress_counted_seq  BIGINT   NOT NULL DEFAULT 0,
    ADD COLUMN progress_counted_at   TIMESTAMPTZ,
    ADD CONSTRAINT delivery_cell_states_components_array
        CHECK (status_components IS NULL OR jsonb_typeof(status_components) = 'array'),
    ADD CONSTRAINT delivery_cell_states_components_with_status
        CHECK (status_components IS NULL OR status_uid IS NOT NULL),
    ADD CONSTRAINT delivery_cell_states_unobservable_whole CHECK (
        (unobservable_session IS NULL) = (unobservable_seq IS NULL)
        AND (unobservable_session IS NULL) = (unobservable_reason IS NULL)),
    ADD CONSTRAINT delivery_cell_states_unobservable_reason CHECK (unobservable_reason IN (
        'DUPLICATE_REGISTRATION', 'APP_NAMESPACE_AMBIGUOUS', 'RELEASE_MISSING', 'READ_FAILED')),
    ADD CONSTRAINT delivery_cell_states_progress_counted CHECK (
        (progress_counted_at IS NULL OR progress_counted_session IS NOT NULL)
        AND progress_consumed >= interval '0');

-- delivery_acknowledge_command of 000103, which also drops the components of the status
-- it drops.
CREATE OR REPLACE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_acknowledge_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_generation < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_acknowledge_command: an empty UID or one above 128 bytes, a generation below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'acknowledged', false) THEN
        IF COALESCE(cmd.acked_resource_uid = p_resource_uid AND cmd.acked_generation = p_generation
                    AND cmd.acked_snapshot_digest = p_snapshot_digest, false) THEN
            RETURN 'replayed';
        END IF;
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'blocked', false) THEN
        RETURN 'diverged';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN 'not_current';
    END IF;
    IF cmd.kind <> 'apply' THEN
        RETURN 'not_apply';
    END IF;
    IF p_snapshot_digest IS DISTINCT FROM cmd.snapshot_digest THEN
        UPDATE public.delivery_commands c
        SET state = 'blocked', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
            last_error = format('the cell holds digest %s under revision %s, not %s',
                p_snapshot_digest, cmd.revision, cmd.snapshot_digest)
        WHERE c.id = p_id;
        RETURN 'diverged';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
               WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                 AND r.resource_uid = p_resource_uid) THEN
        RETURN 'uid_retired';
    END IF;

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, acked_resource_uid,
            acked_epoch, acked_revision, updated_at)
        VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid,
            cmd.placement_epoch, cmd.revision, clock_timestamp());
    ELSE
        IF st.acked_resource_uid <> p_resource_uid THEN
            INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, st.acked_resource_uid)
            ON CONFLICT DO NOTHING;
        END IF;
        -- The key and the UID move, the version moves and the status of the old key goes
        -- (StatusVersion Ack), even when the key read back is the one held: a status sent
        -- at the old version was read before this acknowledgement.
        UPDATE public.delivery_cell_states s
        SET acked_resource_uid = p_resource_uid, acked_epoch = cmd.placement_epoch,
            acked_revision = cmd.revision, status_version = s.status_version + 1,
            status_uid = NULL, status_epoch = NULL, status_revision = NULL,
            status_generation = NULL, status_observed_generation = NULL, status_ready = false,
            status_digest = NULL, status_received_at = NULL, status_base_version = NULL,
            status_components = NULL,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    END IF;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_snapshot_digest = p_snapshot_digest, completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

-- Opens one report of the cell's observation session, of a timeout above 0 and at most a
-- day. Outcomes:
--   opened    the report opened the cell's next observation session: its session ID is
--             new, or the cell's latest message is older than the observation timeout;
--   taken     the session's next report;
--   unchanged the session's latest report again;
--   stale     a report older than the session's latest, or of a session already replaced.
-- The instant of the report is read once the cell's row is held: a wait for the lock is
-- time the cell was not seen.
CREATE FUNCTION delivery_observe_cell(p_cell_id TEXT, p_session_id UUID, p_report_seq BIGINT,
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

DROP FUNCTION delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT);
CREATE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_version BIGINT,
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

-- The agent could not observe the environment in a report of the cell's current session,
-- and says why. It carries nothing of the environment: the status held and its version
-- stay. It ends the interval the deadline counts (ResetOnUnavailable): the environment is
-- not decidable, and only a status of a later report counts again. A report later than
-- the last one counted for the environment is taken even when a later report opened
-- since; the model's Blinds. Only a message of the session's latest report, within the
-- timeout, keeps the cell observed. Outcomes: taken, or stale (no acknowledgement of the
-- environment in the cell, another session, a report of a session that ended under the
-- same session ID, a report not opened yet, or one no later than the last report counted
-- for the environment).
CREATE FUNCTION delivery_report_unobservable(p_cell_id TEXT, p_environment_uid UUID,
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

-- Whether c is a component as the release's status holds it: the seven fields, the
-- names, roles and reasons of the CRD's patterns, a state of its enum, and the epoch,
-- revision and generation integers from 1 that a BIGINT holds.
CREATE FUNCTION delivery_component_is_whole(c JSONB)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT jsonb_typeof(c) = 'object'
       AND (SELECT count(*) FROM jsonb_object_keys(c)) = 7
       AND c ?& ARRAY['name', 'role', 'epoch', 'revision', 'generation', 'state', 'reason']
       AND jsonb_typeof(c->'name') = 'string' AND (c->>'name') ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'
       AND jsonb_typeof(c->'role') = 'string' AND (c->>'role') ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'
       AND jsonb_typeof(c->'state') = 'string'
       AND (c->>'state') IN ('Ready', 'Progressing', 'Stalled', 'Unknown', 'Paused')
       AND jsonb_typeof(c->'reason') = 'string' AND (c->>'reason') ~ '^[A-Za-z]([A-Za-z0-9_,:]{0,126}[A-Za-z0-9_])?$'
       AND (SELECT bool_and(jsonb_typeof(c->k) = 'number' AND (c->>k) ~ '^[1-9][0-9]{0,18}$'
                            AND (c->>k)::numeric <= 9223372036854775807)
            FROM unnest(ARRAY['epoch', 'revision', 'generation']) k)
$$;

-- Privileges, as in 000093: the serving roles write these tables only through the
-- functions; the request role reads the cells' observations, not the sessions they
-- replaced. The observations are a cell's, no tenant's: no row security. The default
-- privileges of the schema grant every new table to the serving roles; the grants here
-- take that back first.
REVOKE ALL ON delivery_cell_observations, delivery_cell_observation_sessions FROM PUBLIC;
REVOKE ALL ON delivery_cell_observations, delivery_cell_observation_sessions FROM loop_runtime_worker;
GRANT SELECT ON delivery_cell_observations, delivery_cell_observation_sessions TO loop_runtime_worker;
REVOKE ALL ON FUNCTION delivery_observe_cell(TEXT, UUID, BIGINT, FLOAT8),
    delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT, UUID, BIGINT, JSONB),
    delivery_report_unobservable(TEXT, UUID, UUID, BIGINT, TEXT),
    delivery_component_is_whole(JSONB)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_observe_cell(TEXT, UUID, BIGINT, FLOAT8),
    delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT, UUID, BIGINT, JSONB),
    delivery_report_unobservable(TEXT, UUID, UUID, BIGINT, TEXT)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_observations, delivery_cell_observation_sessions FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_observations, delivery_cell_observation_sessions FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_cell_observations TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
