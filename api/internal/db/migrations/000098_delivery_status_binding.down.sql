-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Goes back to 000093's binding of the resource UID alone, and to 000092's revision lock.
-- The functions of 000092 and 000093 come back as they were. 000093 cannot express what
-- 000098 records: a binding a rebind moved under a key whose apply acknowledged another
-- UID would leave every later status of that UID stale under 000093's functions, and a
-- record has no column there. So the rollback runs only on a database where nothing of it
-- was recorded (no cell state, no acknowledgement, no rebind, no retired UID or record),
-- and otherwise refuses, says why, and changes nothing. The forced row security is set
-- aside for that check, as only the owner can.

BEGIN;

ALTER TABLE delivery_cell_states NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_uids NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_records NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM delivery_cell_states)
       OR EXISTS (SELECT 1 FROM delivery_commands WHERE state = 'acknowledged' OR kind = 'rebind')
       OR EXISTS (SELECT 1 FROM delivery_retired_uids)
       OR EXISTS (SELECT 1 FROM delivery_retired_records) THEN
        RAISE EXCEPTION '000093 cannot express the bindings, rebinds and retirements this database recorded under 000098: roll back only a database without them'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;
ALTER TABLE delivery_retired_records FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_uids FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_cell_states FORCE ROW LEVEL SECURITY;

CREATE OR REPLACE FUNCTION delivery_record_revision(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA)
RETURNS TABLE (replayed BOOLEAN, environment_uid UUID, revision BIGINT, placement_epoch BIGINT,
    cell_id TEXT, operation_id UUID, operation_kind TEXT, request_digest TEXT, snapshot_digest TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    rev public.delivery_revisions;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest, p_snapshot) > 0 THEN
        RAISE EXCEPTION 'delivery_record_revision takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- What the outbox carries today: each kind delivers the whole revision to the
    -- environment's cell. A compensation must restore what was ACTIVE before the operation
    -- it cancels (the model's CommitCancel), which the outbox cannot know yet.
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote', 'scale',
        'domain', 'pause', 'resume', 'remove_app', 'run_definition') THEN
        RAISE EXCEPTION 'delivery outbox does not carry operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;

    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.tenant_id = p_tenant_id AND r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id;
    IF FOUND THEN
        IF NOT COALESCE(rev.request_digest = p_request_digest AND rev.operation_kind = p_operation_kind, false) THEN
            RAISE EXCEPTION 'operation % of environment % recorded revision % as % with another request',
                p_operation_id, p_environment_uid, rev.revision, rev.operation_kind
                USING ERRCODE = 'LD002';
        END IF;
        RETURN QUERY SELECT true, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
            rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
        RETURN;
    END IF;

    IF env.inflight_operation_id IS NOT NULL THEN
        RAISE EXCEPTION 'environment % runs operation %', p_environment_uid, env.inflight_operation_id
            USING ERRCODE = 'LD003';
    END IF;
    UPDATE public.delivery_environments e
    SET last_revision = e.last_revision + 1,
        inflight_operation_id = p_operation_id, inflight_operation_kind = p_operation_kind
    WHERE e.environment_uid = env.environment_uid
    RETURNING * INTO env;

    INSERT INTO public.delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
        operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
    VALUES (env.environment_uid, env.last_revision, env.tenant_id, env.placement_epoch, env.cell_id,
        p_operation_id, p_operation_kind, p_request_digest, p_snapshot, encode(sha256(p_snapshot), 'hex'))
    RETURNING * INTO rev;

    -- The cell must never be handed the older command again; the guard trigger drops its
    -- claim. A pending command with a key at or above the new one stays, and the new
    -- command then collides with it on the one-pending index.
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = env.environment_uid AND c.cell_id = env.cell_id
      AND c.state = 'pending'
      AND (c.placement_epoch, c.revision) < (env.placement_epoch, env.last_revision);

    INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
        revision_cell_id, kind, snapshot_digest, next_attempt_at)
    VALUES (env.tenant_id, env.environment_uid, env.cell_id, env.placement_epoch, env.last_revision,
        env.cell_id, 'apply', rev.snapshot_digest, clock_timestamp());

    RETURN QUERY SELECT false, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

DROP FUNCTION IF EXISTS delivery_report_status(TEXT, UUID, TEXT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT);
DROP FUNCTION IF EXISTS delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, TEXT, BIGINT, TEXT);
DROP TABLE IF EXISTS delivery_retired_records;


CREATE OR REPLACE FUNCTION delivery_commands_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'delivery command % is % and never changes again', OLD.id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.id, NEW.tenant_id, NEW.environment_uid, NEW.cell_id, NEW.placement_epoch, NEW.revision,
        NEW.revision_cell_id, NEW.kind, NEW.snapshot_digest)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.environment_uid, OLD.cell_id, OLD.placement_epoch, OLD.revision,
        OLD.revision_cell_id, OLD.kind, OLD.snapshot_digest) THEN
        RAISE EXCEPTION 'delivery command % keeps its identity and key', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.attempts < OLD.attempts THEN
        RAISE EXCEPTION 'delivery command % attempts only grow (% to %)', OLD.id, OLD.attempts, NEW.attempts
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IN ('superseded', 'failed') THEN
        NEW.claim_id := NULL;
        NEW.claim_expires_at := NULL;
    END IF;
    RETURN NEW;
END
$$;

ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_whole;
ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_from_bound_pair;
ALTER TABLE delivery_cell_states
    DROP COLUMN status_record_uid, DROP COLUMN binding_generation, DROP COLUMN bound_record_uid;
ALTER TABLE delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_status_from_bound CHECK (status_uid IS NULL OR status_uid = bound_uid),
    ADD CONSTRAINT delivery_cell_states_status_whole CHECK (
        (status_uid IS NULL) = (status_epoch IS NULL)
        AND (status_uid IS NULL) = (status_revision IS NULL)
        AND (status_uid IS NULL) = (status_received_at IS NULL)
        AND (status_uid IS NOT NULL OR NOT status_ready));

ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked_record_uid_length;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP COLUMN acked_record_uid, DROP COLUMN acked_snapshot_digest;
ALTER TABLE delivery_commands
    ADD COLUMN acked_replaces_uid TEXT,
    ADD CONSTRAINT delivery_commands_acked
        CHECK ((state = 'acknowledged') = (acked_resource_uid IS NOT NULL AND acked_generation IS NOT NULL)),
    ADD CONSTRAINT delivery_commands_acked_replaces_uid_length CHECK (octet_length(acked_replaces_uid) <= 128) NOT VALID;

DROP INDEX uq_delivery_commands_key;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_key
    UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind);
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_target_uids;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_rebind_target;
ALTER TABLE delivery_commands DROP COLUMN target_record_uid, DROP COLUMN target_resource_uid;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_apply_cell;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_apply_cell
    CHECK (kind <> 'apply' OR cell_id = revision_cell_id);
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_kind_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_kind_check
    CHECK (kind IN ('apply', 'retire'));

CREATE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT, p_replaces_uid TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument but p_replaces_uid'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_generation < 1 OR p_snapshot_digest !~ '^[0-9a-f]{64}$'
       OR p_replaces_uid = '' OR p_replaces_uid = p_resource_uid THEN
        RAISE EXCEPTION 'delivery_acknowledge_command: an empty UID, a generation below 1, a digest that is not hex SHA-256, or a UID replacing itself'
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
                    AND cmd.snapshot_digest = p_snapshot_digest, false)
           AND cmd.acked_replaces_uid IS NOT DISTINCT FROM p_replaces_uid THEN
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

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    IF p_replaces_uid IS NOT NULL AND NOT COALESCE(FOUND AND st.bound_uid = p_replaces_uid, false) THEN
        RETURN 'uid_not_bound';
    END IF;
    IF NOT FOUND OR st.bound_uid <> p_resource_uid THEN
        IF FOUND AND p_replaces_uid IS NULL THEN
            RETURN 'uid_not_bound';
        END IF;
        IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                   WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                     AND r.resource_uid = p_resource_uid) THEN
            RETURN 'uid_retired';
        END IF;
        IF st.environment_uid IS NULL THEN
            INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid,
                acked_epoch, acked_revision, bound_at, updated_at)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid,
                cmd.placement_epoch, cmd.revision, clock_timestamp(), clock_timestamp());
        ELSE
            INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, st.bound_uid);
            UPDATE public.delivery_cell_states s
            SET bound_uid = p_resource_uid, status_uid = NULL, status_epoch = NULL, status_revision = NULL,
                status_generation = NULL, status_observed_generation = NULL, status_ready = false,
                status_digest = NULL, status_received_at = NULL,
                bound_at = clock_timestamp(), updated_at = clock_timestamp()
            WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
        END IF;
    END IF;

    UPDATE public.delivery_cell_states s
    SET acked_epoch = cmd.placement_epoch, acked_revision = cmd.revision, updated_at = clock_timestamp()
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_replaces_uid = p_replaces_uid,
        completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

CREATE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_resource_uid TEXT,
    p_seq BIGINT, p_epoch BIGINT, p_revision BIGINT, p_generation BIGINT, p_observed_generation BIGINT,
    p_ready BOOLEAN, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    IF num_nulls(p_cell_id, p_environment_uid, p_resource_uid, p_seq, p_epoch, p_revision, p_generation,
                 p_observed_generation, p_ready, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_seq < 1 OR p_epoch < 1 OR p_revision < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID, a sequence, epoch or revision below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
      AND c.placement_epoch = p_epoch AND c.revision = p_revision AND c.kind = 'apply'
    FOR KEY SHARE;
    IF NOT FOUND THEN
        RETURN 'stale';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF FOUND AND st.accepted_seq >= p_seq THEN
        RETURN 'stale';
    END IF;
    IF cmd.state = 'pending' THEN
        IF cmd.snapshot_digest = p_snapshot_digest
           AND NOT EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                           WHERE r.environment_uid = p_environment_uid AND r.cell_id = p_cell_id
                             AND r.resource_uid = p_resource_uid) THEN
            RETURN 'ahead';
        END IF;
        RETURN 'stale';
    END IF;
    IF NOT COALESCE(cmd.state = 'acknowledged' AND cmd.acked_resource_uid = p_resource_uid
                    AND cmd.snapshot_digest = p_snapshot_digest
                    AND st.bound_uid = p_resource_uid AND st.acked_epoch = p_epoch, false) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_states s
    SET accepted_seq = p_seq, status_uid = p_resource_uid, status_epoch = p_epoch,
        status_revision = p_revision, status_generation = p_generation,
        status_observed_generation = p_observed_generation, status_ready = p_ready,
        status_digest = p_snapshot_digest, status_received_at = clock_timestamp(),
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'accepted';
END
$$;

REVOKE ALL ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    TO loop_runtime_worker;

COMMIT;
