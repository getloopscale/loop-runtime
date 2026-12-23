-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- One delivery call per transaction for the cells' side of the worker role (#1094, #1194).
--
-- Each delivery function is free of lock cycles when it runs alone in its transaction. A
-- worker transaction that held a command or a cell state from one call and then asked
-- for an environment's row in the next could close a cycle with a new revision, which
-- locks that row and then waits for the command; PostgreSQL then aborted one of them with
-- 40P01. Two rules close every such composition:
--
--   - A cell call (claim, defer, fail, acknowledge, status) runs only as the first call
--     of its transaction that writes or locks a row: it is refused when the transaction
--     already holds a transaction ID, which every row write or row lock assigns and
--     nothing takes back, or when another cell call already ran in it.
--   - A write-path call (register, record, settle) is refused after a cell call in the
--     same transaction. The write path itself keeps running inside a business
--     transaction, the request role's and the worker's platform operations alike: a
--     revision locks the environment's row before anything else it locks.
--
-- Both refusals raise LD007 before the function reads its arguments. Only the worker
-- role (session_user, as the outbox's policies decide) is held to the cell rule. The mark
-- of a cell call is a setting local to the transaction; a worker that clears it with
-- set_config only lets its own next call wait in a cycle that PostgreSQL still breaks.
-- The functions keep their owner, grants and bodies, with one PERFORM added first.

BEGIN;

CREATE FUNCTION delivery_cell_call_alone(p_function TEXT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF session_user <> 'loop_runtime_worker' THEN
        RETURN;
    END IF;
    IF COALESCE(current_setting('loop_runtime.delivery_cell_call', true), '') <> '' THEN
        RAISE EXCEPTION '% runs in a transaction of its own: % already ran in this one', p_function,
            current_setting('loop_runtime.delivery_cell_call', true)
            USING ERRCODE = 'LD007';
    END IF;
    IF pg_current_xact_id_if_assigned() IS NOT NULL THEN
        RAISE EXCEPTION '% runs in a transaction of its own: this one already wrote or locked a row', p_function
            USING ERRCODE = 'LD007';
    END IF;
    PERFORM set_config('loop_runtime.delivery_cell_call', p_function, true);
END
$$;

CREATE FUNCTION delivery_write_after_cell_call(p_function TEXT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF COALESCE(current_setting('loop_runtime.delivery_cell_call', true), '') <> '' THEN
        RAISE EXCEPTION '% cannot follow % in one transaction', p_function,
            current_setting('loop_runtime.delivery_cell_call', true)
            USING ERRCODE = 'LD007';
    END IF;
END
$$;

REVOKE ALL ON FUNCTION delivery_cell_call_alone(TEXT), delivery_write_after_cell_call(TEXT) FROM PUBLIC;

CREATE OR REPLACE FUNCTION delivery_claim_commands(p_cell_id TEXT, p_lease_seconds FLOAT8, p_batch INTEGER)
RETURNS TABLE (id UUID, tenant_id TEXT, environment_uid UUID, cell_id TEXT, placement_epoch BIGINT,
    revision BIGINT, kind TEXT, snapshot_digest TEXT, claim_id UUID, claim_expires_at TIMESTAMPTZ,
    attempts INTEGER, operation_id UUID, operation_kind TEXT, snapshot BYTEA)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_cell_call_alone('delivery_claim_commands');
    IF num_nulls(p_cell_id, p_lease_seconds, p_batch) > 0 THEN
        RAISE EXCEPTION 'delivery_claim_commands takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_lease_seconds <= 0 OR p_batch <= 0 THEN
        RAISE EXCEPTION 'a claim needs a positive lease and batch, got % s and %', p_lease_seconds, p_batch
            USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    UPDATE public.delivery_commands c
    SET claim_id = gen_random_uuid(),
        claim_expires_at = t.expires_at,
        next_attempt_at = t.expires_at,
        attempts = c.attempts + 1,
        updated_at = clock_timestamp()
    FROM public.delivery_revisions r,
        (SELECT clock_timestamp() + make_interval(secs => p_lease_seconds) AS expires_at) t
    WHERE r.environment_uid = c.environment_uid AND r.revision = c.revision
      AND c.id = ANY(ARRAY(
        SELECT d.id FROM public.delivery_commands d
        WHERE d.cell_id = p_cell_id AND d.state = 'pending'
          AND d.next_attempt_at <= clock_timestamp()
          AND (d.claim_id IS NULL OR d.claim_expires_at <= clock_timestamp())
        ORDER BY d.next_attempt_at, d.id
        LIMIT p_batch
        FOR UPDATE SKIP LOCKED
      ))
    RETURNING c.id, c.tenant_id, c.environment_uid, c.cell_id, c.placement_epoch, c.revision,
        c.kind, c.snapshot_digest, c.claim_id, c.claim_expires_at, c.attempts,
        r.operation_id, r.operation_kind, r.snapshot;
END
$$;

CREATE OR REPLACE FUNCTION delivery_defer_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID, p_retry_seconds FLOAT8, p_last_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    PERFORM public.delivery_cell_call_alone('delivery_defer_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_retry_seconds, p_last_error) > 0 THEN
        RAISE EXCEPTION 'delivery_defer_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_retry_seconds < 0 THEN
        RAISE EXCEPTION 'a negative retry delay: % s', p_retry_seconds USING ERRCODE = 'LD006';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN false;
    END IF;
    UPDATE public.delivery_commands c
    SET claim_id = NULL, claim_expires_at = NULL,
        next_attempt_at = clock_timestamp() + make_interval(secs => p_retry_seconds),
        last_error = p_last_error, updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN true;
END
$$;

CREATE OR REPLACE FUNCTION delivery_fail_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID, p_last_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    PERFORM public.delivery_cell_call_alone('delivery_fail_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_last_error) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN false;
    END IF;
    UPDATE public.delivery_commands c
    SET state = 'failed', last_error = p_last_error, completed_at = clock_timestamp(),
        updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN true;
END
$$;

CREATE OR REPLACE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT, p_replaces_uid TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    PERFORM public.delivery_cell_call_alone('delivery_acknowledge_command');
    -- p_replaces_uid is the one argument that may be NULL: the reply shows no UID gone.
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
    -- A reply that names a UID gone must name the bound one, and only to bind another.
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

    -- The acknowledged key only grows: only the newest command of the pair is pending.
    UPDATE public.delivery_cell_states s
    SET acked_epoch = cmd.placement_epoch, acked_revision = cmd.revision, updated_at = clock_timestamp()
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_replaces_uid = p_replaces_uid,
        completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

CREATE OR REPLACE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_resource_uid TEXT,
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
    PERFORM public.delivery_cell_call_alone('delivery_report_status');
    IF num_nulls(p_cell_id, p_environment_uid, p_resource_uid, p_seq, p_epoch, p_revision, p_generation,
                 p_observed_generation, p_ready, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_seq < 1 OR p_epoch < 1 OR p_revision < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID, a sequence, epoch or revision below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    -- FOR KEY SHARE waits for an acknowledgement of the command (FOR UPDATE) and lets the
    -- outbox's own updates of a pending command through: a pending command can only be
    -- acknowledged, and a command that left pending never changes again.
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
    -- An acknowledged command left a cell state behind in the same transaction.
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

CREATE OR REPLACE FUNCTION delivery_register_environment(p_tenant_id TEXT, p_project_id TEXT, p_environment TEXT, p_cell_id TEXT)
RETURNS SETOF public.delivery_environments
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_write_after_cell_call('delivery_register_environment');
    IF num_nulls(p_tenant_id, p_project_id, p_environment, p_cell_id) > 0 THEN
        RAISE EXCEPTION 'delivery_register_environment takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    INSERT INTO public.delivery_environments (tenant_id, project_id, environment, cell_id)
    VALUES (p_tenant_id, p_project_id, p_environment, p_cell_id)
    ON CONFLICT (tenant_id, project_id, environment) WHERE deleted_at IS NULL
    DO UPDATE SET last_revision = public.delivery_environments.last_revision
    RETURNING *;
END
$$;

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
    PERFORM public.delivery_write_after_cell_call('delivery_record_revision');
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

CREATE OR REPLACE FUNCTION delivery_settle_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_write_after_cell_call('delivery_settle_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_settle_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    UPDATE public.delivery_environments e
    SET inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
      AND e.inflight_operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
END
$$;

COMMIT;
