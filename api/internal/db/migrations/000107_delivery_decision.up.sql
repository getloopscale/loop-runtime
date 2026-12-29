-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_observe_cell from delivery_cell_observation
-- replaces function delivery_report_status from delivery_cell_observation
-- replaces function delivery_report_unobservable from delivery_cell_observation

-- The decision that ends a delivery operation (#1094 part (d), plan sections 4.4, 4.5 and
-- 4.7; formal/delivery/ActivationDecision.tla).
--
-- An activator, a worker with a lease, asks for a certification of the environment's
-- operation in flight (delivery_request_certification), then decides on it
-- (delivery_decide). Cancellation (delivery_cancel) is the other outcome of the same
-- conditional step: both lock the environment's row first and end the operation through
-- delivery_finish_operation (000106) in their own transaction, so only one of them wins
-- and the terminal is the only event of the end.
--
-- A request moves the environment's status version, so only a status the cell read after
-- it can certify. A status of the same content is taken again while an open request is
-- newer than the version the held status was accepted from (ActivationDecision.tla Accept).
-- Every accepted status records the observation session it was taken in, and a status of
-- an earlier session never certifies.
--
-- The cell's clock. Each cell's row keeps the highest instant any write of the cell
-- recorded (clock_high_water), and every function of the cell reads the cell's clock as
-- GREATEST(clock_timestamp(), clock_high_water). A step back of the database's clock then
-- cannot shorten a silence a decision or a report already saw (#1517). The decision and the
-- request hold the cell's row while they judge the observation, so a message still
-- uncommitted is waited for instead of being read around (#1518).
--
-- Lock order: the environment's row (FOR NO KEY UPDATE), the request, the cell's state of
-- the environment, then the cell's observation, as the reports take the cell's state before
-- the cell's observation and delivery_finish_operation takes the environment's row first.
--
-- DEGRADED after the activation and its event are not recorded yet.
--
-- Errors as in 000092 and 000106. New:
--   LD034 the certification request is unknown to the environment

BEGIN;

-- The delivery tables this migration changes, all at once and never waiting while it holds
-- part of them: the functions take them in more than one order, so waiting on one while
-- holding another could close a cycle with a call in flight.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_revisions, delivery_commands, delivery_cell_states,
                delivery_cell_observations IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION '000107 could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;


ALTER TABLE delivery_cell_observations
    ADD COLUMN clock_high_water TIMESTAMPTZ;
UPDATE delivery_cell_observations SET clock_high_water = GREATEST(seen_at, clock_timestamp());
ALTER TABLE delivery_cell_observations
    ALTER COLUMN clock_high_water SET NOT NULL,
    ADD CONSTRAINT delivery_cell_observations_clock CHECK (clock_high_water >= seen_at);

ALTER TABLE delivery_cell_states
    -- The observation session the status held was taken in: NULL when the status named no
    -- report of the cell's session then.
    ADD COLUMN status_session BIGINT,
    -- The latest report of an observation session a status of the environment named, taken
    -- or unchanged: a status of an earlier report of the session is one the cell overtook.
    ADD COLUMN evidence_session BIGINT,
    ADD COLUMN evidence_seq BIGINT,
    ADD CONSTRAINT delivery_cell_states_evidence
        CHECK ((evidence_session IS NULL) = (evidence_seq IS NULL) AND evidence_seq >= 1);

-- A worker read a status version in the transaction that moved it until this migration
-- revoked that read (see the grants below), and a rolled back transaction could show it
-- one above the version kept. Every version moves by one now, so a status the cell read at
-- a version shown that way is stale, and none can be the version of a later request.
UPDATE delivery_cell_states SET status_version = status_version + 1, updated_at = clock_timestamp();

CREATE TABLE delivery_certification_requests (
    request_id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    environment_uid     UUID        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    operation_id        UUID        NOT NULL,
    revision            BIGINT      NOT NULL,
    cell_id             TEXT        NOT NULL,
    -- The cell's observation session the request was issued in.
    observation_session BIGINT      NOT NULL,
    -- The status version the request moved to: a status accepted from it or a later one is
    -- fresh.
    status_version      BIGINT      NOT NULL,
    issued_at           TIMESTAMPTZ NOT NULL,
    valid_until         TIMESTAMPTZ NOT NULL,
    -- Set by the activation that took the request; a request is only taken by the
    -- activation that ends its operation, so nothing reads it to decide.
    closed_at           TIMESTAMPTZ,
    CHECK (valid_until > issued_at AND (closed_at IS NULL OR closed_at >= issued_at)),
    -- The revision's keys of 000092, so the rollback of a migration before this one keeps
    -- them: the request's function takes both from the one revision of the operation.
    CONSTRAINT delivery_certification_requests_revision
        FOREIGN KEY (environment_uid, revision) REFERENCES delivery_revisions (environment_uid, revision)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_certification_requests_operation
        FOREIGN KEY (environment_uid, operation_id) REFERENCES delivery_revisions (environment_uid, operation_id)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_certification_requests_environment
        FOREIGN KEY (environment_uid, tenant_id) REFERENCES delivery_environments (environment_uid, tenant_id)
        ON DELETE RESTRICT
);
CREATE INDEX delivery_certification_requests_environment_version
    ON delivery_certification_requests (environment_uid, status_version);

ALTER TABLE delivery_certification_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_certification_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_certification_requests_tenant_isolation ON delivery_certification_requests
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_certification_requests_worker_functions ON delivery_certification_requests TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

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
    -- waits for it and goes on below with the row it wrote. One instant for every column,
    -- so the row holds clock_high_water >= seen_at >= reported_at.
    now_ := clock_timestamp();
    INSERT INTO public.delivery_cell_observations AS o (cell_id, session_id, observation_session,
        report_seq, session_first_seq, reported_at, seen_at, clock_high_water, observation_timeout, updated_at)
    VALUES (p_cell_id, p_session_id, 1, p_report_seq, p_report_seq, now_, now_, now_,
        make_interval(secs => p_observation_timeout_seconds), now_)
    ON CONFLICT (cell_id) DO NOTHING
    RETURNING * INTO obs;
    IF FOUND THEN
        INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
        VALUES (p_cell_id, p_session_id, 1, obs.reported_at);
        RETURN 'opened';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    -- The cell's clock never goes back: a clock behind the highest instant the cell's row
    -- recorded reads that instant, so a silence a decision saw stays seen.
    now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
    silent := obs.seen_at < now_ - obs.observation_timeout;
    UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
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
    observed BOOLEAN;
    now_ TIMESTAMPTZ;
    taken_in BIGINT;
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
    -- The cell's row, after the environment's as every function of the outbox takes them.
    -- The status is of the session it was taken in when it names one of that session's
    -- reports; only such a status certifies (000107).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    observed := FOUND;
    IF observed THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
        IF obs.session_id = p_session_id AND p_report_seq BETWEEN obs.session_first_seq AND obs.report_seq THEN
            taken_in := obs.observation_session;
        END IF;
    END IF;
    -- A status of a report before the latest one of its session a status of the
    -- environment named is a message the cell overtook: it replaces nothing (a Ready read
    -- before a status not Ready would otherwise certify). The latest report is kept
    -- whatever the status's outcome, unchanged included.
    IF taken_in IS NOT NULL THEN
        IF st.evidence_session = taken_in AND p_report_seq < st.evidence_seq THEN
            RETURN 'stale';
        END IF;
        UPDATE public.delivery_cell_states s
        SET evidence_session = taken_in, evidence_seq = p_report_seq
        WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    END IF;
    -- The same content in the same session is unchanged, unless a certification request is
    -- newer than the version the status held was accepted from: then it is taken again, from
    -- the version handed out after the request (ActivationDecision.tla Accept). Once taken
    -- from it, the request is no longer newer.
    IF (st.status_uid, st.status_generation, st.status_observed_generation, st.status_ready,
        st.status_digest, st.status_components, st.status_session)
       IS NOT DISTINCT FROM
       (p_resource_uid, p_generation, p_observed_generation, p_ready, p_snapshot_digest, p_components, taken_in)
       AND NOT EXISTS (SELECT 1 FROM public.delivery_certification_requests q
                       WHERE q.environment_uid = p_environment_uid AND q.status_version > st.status_base_version) THEN
        outcome := 'unchanged';
    ELSE
        UPDATE public.delivery_cell_states s
        SET status_version = s.status_version + 1, status_uid = p_resource_uid, status_epoch = p_epoch,
            status_revision = p_revision, status_generation = p_generation,
            status_observed_generation = p_observed_generation, status_ready = p_ready,
            status_digest = p_snapshot_digest, status_components = p_components, status_session = taken_in,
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
    IF NOT observed OR obs.session_id <> p_session_id OR obs.report_seq <> p_report_seq
       OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN outcome;
    END IF;
    UPDATE public.delivery_cell_observations o
    SET seen_at = now_, updated_at = clock_timestamp()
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
            WHEN st.progress_operation_id IS DISTINCT FROM op THEN GREATEST(obs.reported_at, now_)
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
    now_ TIMESTAMPTZ;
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
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.session_id <> p_session_id OR p_report_seq > obs.report_seq
       OR p_report_seq < obs.session_first_seq
       OR (st.progress_counted_session = obs.observation_session AND st.progress_counted_seq >= p_report_seq) THEN
        RETURN 'stale';
    END IF;
    IF p_report_seq = obs.report_seq AND obs.seen_at >= now_ - obs.observation_timeout THEN
        UPDATE public.delivery_cell_observations o
        SET seen_at = now_, updated_at = clock_timestamp()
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

-- The component roots of a revision's snapshot (manifests.RenderSnapshot, version 1): the
-- components the cell must report Ready before the revision certifies.
CREATE FUNCTION delivery_required_components(p_snapshot BYTEA)
RETURNS TEXT[]
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT COALESCE(array_agg(r->>'name' ORDER BY r->>'name'), ARRAY[]::TEXT[])
    FROM jsonb_array_elements(convert_from(p_snapshot, 'UTF8')::jsonb -> 'roots') e(r)
    WHERE r->>'unit' = 'component'
$$;

-- A revision certifies only when one status reports every component of it, and a status
-- holds at most 64 components (delivery_report_status): a revision of more could never
-- activate, so none is written (manifests.MaxSnapshotComponents renders none either).
-- The bound holds for every revision written from now on. A revision written before it is
-- kept as it is, unless an operation in flight is of it: such an operation could never
-- certify, so the migration refuses to run until it ends.
ALTER TABLE delivery_revisions ADD CONSTRAINT delivery_revisions_component_bound
    CHECK (cardinality(public.delivery_required_components(snapshot)) <= 64) NOT VALID;
DO $$
DECLARE
    r RECORD;
    components INT;
BEGIN
    FOR r IN SELECT v.environment_uid, v.revision, v.snapshot FROM delivery_environments e
             JOIN delivery_revisions v ON v.environment_uid = e.environment_uid
             JOIN delivery_operations o ON o.environment_uid = e.environment_uid
                 AND o.operation_id = e.inflight_operation_id AND o.revision = v.revision
    LOOP
        BEGIN
            components := cardinality(public.delivery_required_components(r.snapshot));
        EXCEPTION WHEN invalid_text_representation OR character_not_in_repertoire OR untranslatable_character THEN
            components := NULL;
        END;
        IF components IS NULL OR components > 64 THEN
            RAISE EXCEPTION '000107: the operation in flight of environment % is of revision %, whose snapshot is not JSON or holds more than 64 components; end the operation first',
                r.environment_uid, r.revision USING ERRCODE = 'check_violation';
        END IF;
    END LOOP;
END
$$;

-- Issues a certification request for the environment's operation in flight, or returns the
-- one still current: of the operation, of the cell's current observation session, open
-- and within its validity. A new request moves the environment's status version, so only
-- a status read after it certifies (ActivationDecision.tla Request). Outcomes:
--   issued                   a new request
--   current                  the request still current, unchanged
--   stale                    no operation in flight
--   not_acknowledged         the cell has not acknowledged the operation's revision
--   observation_unavailable  the cell is not observed now
CREATE FUNCTION delivery_request_certification(p_environment_uid UUID, p_validity_seconds FLOAT8)
RETURNS TABLE (outcome TEXT, request_id UUID, operation_id UUID, revision BIGINT,
    issued_at TIMESTAMPTZ, valid_until TIMESTAMPTZ)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    rev public.delivery_revisions;
    st  public.delivery_cell_states;
    obs public.delivery_cell_observations;
    q   public.delivery_certification_requests;
    op  public.delivery_operations;
    now_ TIMESTAMPTZ;
    v   BIGINT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_request_certification');
    IF num_nulls(p_environment_uid, p_validity_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_request_certification takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_validity_seconds <= 0 OR p_validity_seconds > 300 THEN
        RAISE EXCEPTION 'delivery_request_certification: a validity of % s is not above 0 and at most 300', p_validity_seconds
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no certification until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF env.inflight_operation_id IS NULL THEN
        RETURN QUERY SELECT 'stale'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    -- Only an operation of 000106 ends by a terminal: a revision recorded without one ends
    -- by its settlement, and no request is issued for it. The operation the environment
    -- holds in flight is in flight: its terminal clears the environment's pointer.
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = env.inflight_operation_id;
    IF NOT FOUND THEN
        RETURN QUERY SELECT 'stale'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = p_environment_uid AND r.revision = op.revision;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = rev.cell_id
    FOR UPDATE;
    IF NOT FOUND OR st.acked_revision <> rev.revision THEN
        RETURN QUERY SELECT 'not_acknowledged'::text, NULL::uuid, env.inflight_operation_id, rev.revision,
            NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = rev.cell_id FOR UPDATE;
    -- A cell's first report still uncommitted is not seen: the request answers that the
    -- cell is not observed, and the activator asks again.
    IF obs.cell_id IS NOT NULL THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, NULL::uuid, env.inflight_operation_id, rev.revision,
            NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO q FROM public.delivery_certification_requests c
    WHERE c.environment_uid = p_environment_uid AND c.operation_id = op.operation_id
      AND c.observation_session = obs.observation_session AND c.valid_until >= now_
    ORDER BY c.issued_at DESC LIMIT 1;
    IF FOUND THEN
        RETURN QUERY SELECT 'current'::text, q.request_id, q.operation_id, q.revision, q.issued_at, q.valid_until;
        RETURN;
    END IF;
    -- A version is only learnt from delivery_status_versions, a call of its own: no worker
    -- reads it in the transaction that moved it, so a version a rolled back transaction
    -- moved to was never handed out (the worker has no SELECT on the cell states or on the
    -- requests).
    UPDATE public.delivery_cell_states s
    SET status_version = s.status_version + 1, updated_at = clock_timestamp()
    WHERE s.environment_uid = st.environment_uid AND s.cell_id = st.cell_id
    RETURNING s.status_version INTO v;
    INSERT INTO public.delivery_certification_requests AS c (environment_uid, tenant_id, operation_id, revision,
        cell_id, observation_session, status_version, issued_at, valid_until)
    VALUES (p_environment_uid, env.tenant_id, op.operation_id, rev.revision, rev.cell_id,
        obs.observation_session, v, now_, now_ + make_interval(secs => p_validity_seconds))
    RETURNING * INTO q;
    RETURN QUERY SELECT 'issued'::text, q.request_id, q.operation_id, q.revision, q.issued_at, q.valid_until;
END
$$;

-- The one decision that activates the revision of a request (plan section 4.4;
-- ActivationDecision.tla Activate). At the instant of the decision, under the
-- environment's lock, the cell's state and the cell's row: the operation of the request
-- is in flight, the cell is observed, the request is of the cell's current session and
-- within its validity, and the latest accepted status was taken in that session, from a
-- version handed out after the request, of the UID the acknowledgement read back, Ready
-- at its generation, with every component of the revision reported once for its intent
-- and Ready. The activation records the operation's terminal through
-- delivery_finish_operation in the same transaction. Outcomes: activated, stale (no
-- operation in flight), superseded, observation_unavailable, expired, not_ready and
-- negative, with the reason of the last four.
CREATE FUNCTION delivery_decide(p_environment_uid UUID, p_request_id UUID)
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
    -- A component of the revision reported for its intent and not Ready is a negative
    -- observation: it holds the activation back whatever else is missing.
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> 'Ready'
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
    IF bad IS NULL AND cardinality(required) = 0 THEN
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

-- Cancels the environment's operation (plan section 4.7; ActivationDecision.tla Cancel):
-- the other outcome of the same conditional step, under the environment's lock. An
-- operation no longer in flight answers stale with how it ended, and nothing changes.
-- The command of the revision not acknowledged yet is superseded; the compensating
-- revision of section 4.7 for one already acknowledged is not recorded yet.
CREATE FUNCTION delivery_cancel(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_cancel');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_cancel takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no cancellation until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    -- The revision's command not acknowledged yet is not delivered any more: superseded,
    -- its claim dropped, so a claim taken before cannot acknowledge it. A command already
    -- acknowledged was written to the cell; its compensation (section 4.7) is not recorded
    -- yet.
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = p_environment_uid AND c.revision = op.revision AND c.state = 'pending';
    PERFORM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, op.revision,
        'cancelled', 'CANCELLED_BY_USER', '');
    RETURN QUERY SELECT 'cancelled'::text, op.operation_id, op.revision, ''::text;
END
$$;

REVOKE ALL ON delivery_certification_requests FROM PUBLIC;
-- The worker learns a status version only from delivery_status_versions, a call of its
-- own (000098): with a SELECT it could read a version in the transaction that moved it and
-- hand it to the cell before a rollback gave the same version to the next status.
REVOKE ALL ON delivery_certification_requests FROM loop_runtime_worker;
REVOKE SELECT ON delivery_cell_states FROM loop_runtime_worker;
REVOKE ALL ON FUNCTION delivery_required_components(BYTEA),
    delivery_request_certification(UUID, FLOAT8),
    delivery_decide(UUID, UUID),
    delivery_cancel(TEXT, UUID, UUID)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_request_certification(UUID, FLOAT8), delivery_decide(UUID, UUID),
    delivery_cancel(TEXT, UUID, UUID)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_certification_requests FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_certification_requests FROM loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_cancel(TEXT, UUID, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
