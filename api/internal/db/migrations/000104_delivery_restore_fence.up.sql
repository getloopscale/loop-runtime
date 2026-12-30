-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_record_revision from delivery_worker_single_call
-- replaces function delivery_settle_operation from delivery_worker_single_call

-- The restore fence of the delivery outbox (phase 8 of #1062; the protocol is
-- formal/delivery/RestoreRecovery.tla).
--
-- A Postgres restore opens a new restore generation. The restore procedure calls
-- delivery_begin_restore, as the schema's owner, before any serving role connects to the
-- restored database. The generation comes from outside the database (the installation's
-- trust anchor, hypothesis H2 of the model): the restored rows may be older than a
-- generation the replaced primary already used, so the database only checks that the new
-- one is above every generation it recorded. In the same transaction every live
-- environment leaves Serving: Recovering when the replay reached the last confirmed
-- commit, RecoveryRequired when the restore knows it did not (hypothesis H1). Every
-- pending command is superseded, so no claim taken before the restore acts again and no
-- cell is handed a command the restored database sent before the fence.
--
-- An environment that is not Serving records no revision and settles no operation, and
-- no command of it is recorded by anyone: a trigger refuses the insert. Statuses are still
-- accepted, as the evidence recovery compares; a status issues no command (000103).
--
-- Order with the serving roles. The restore takes the restores, the environments and the
-- commands in EXCLUSIVE mode before it reads or locks a row, and it never waits while it
-- holds any of them: it asks for all three without waiting and, when any is held, gives
-- back what it took, sleeps and asks again. EXCLUSIVE conflicts with every row lock and
-- every write, so once it holds them no serving role holds a row of those tables and its
-- updates wait for nobody; a serving role that comes after waits for the restore and then
-- finds its environment out of Serving. A serving role may lock a row before its first
-- write (a replayed revision, an acknowledgement waiting for the cell's state), and a
-- restore that waited holding a table lock would close a cycle with it. The generation
-- check runs under READ COMMITTED only: a snapshot taken before the locks could miss a
-- generation committed while the restore waited.
--
-- Row security binds the owner (FORCE, 000092), and an owner session scoped to a tenant
-- sees only that tenant. The restore must reach every tenant: the policies below open
-- the environments and commands to a session connected as the owner itself while
-- delivery_begin_restore runs, which sets loop_runtime.delivery_restore for its own
-- statements and clears it before it returns. A serving role inside a SECURITY DEFINER
-- function is the owner as current_user but never as session_user, so setting the
-- variable gives it nothing.
--
-- What this migration does not do yet: ending the recovery (comparing with the cell's
-- records and sending the current intent again at the new generation) and the cell
-- agent's own fence. Until then an environment that left Serving stays there.

BEGIN;

CREATE TABLE delivery_restores (
    restore_generation BIGINT      PRIMARY KEY CHECK (restore_generation >= 2),
    history_complete   BOOLEAN     NOT NULL,
    began_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE delivery_environments
    ADD COLUMN recovery_mode TEXT NOT NULL DEFAULT 'serving'
    CHECK (recovery_mode IN ('serving', 'recovering', 'recovery_required'));

CREATE POLICY delivery_environments_restore ON delivery_environments TO CURRENT_USER
    USING (session_user = current_user AND current_setting('loop_runtime.delivery_restore', true) = 'on')
    WITH CHECK (session_user = current_user AND current_setting('loop_runtime.delivery_restore', true) = 'on');
CREATE POLICY delivery_commands_restore ON delivery_commands TO CURRENT_USER
    USING (session_user = current_user AND current_setting('loop_runtime.delivery_restore', true) = 'on')
    WITH CHECK (session_user = current_user AND current_setting('loop_runtime.delivery_restore', true) = 'on');

-- No serving role reads or writes the restores: the restore procedure runs as the owner.
-- The table holds no tenant's rows, so it has no row policy; the privileges keep the
-- serving roles out, including the request role's default grant on new tables (000062).
REVOKE ALL ON delivery_restores FROM PUBLIC;
DO $$
DECLARE
    serving TEXT;
BEGIN
    FOREACH serving IN ARRAY ARRAY['loop_runtime_api', 'loop_runtime_worker', 'loop_console'] LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = serving) THEN
            EXECUTE format('REVOKE ALL ON delivery_restores FROM %I', serving);
        END IF;
    END LOOP;
END
$$;

CREATE FUNCTION delivery_begin_restore(p_restore_generation BIGINT, p_history_complete BOOLEAN)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    newest BIGINT;
    deadline TIMESTAMPTZ;
BEGIN
    IF num_nulls(p_restore_generation, p_history_complete) > 0 THEN
        RAISE EXCEPTION 'delivery_begin_restore takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'delivery_begin_restore runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = 'LD022';
    END IF;
    -- One restore at a time, alone on the three tables, and never waiting while it holds
    -- part of them.
    deadline := clock_timestamp() + interval '5 minutes';
    LOOP
        BEGIN
            LOCK TABLE public.delivery_restores, public.delivery_environments, public.delivery_commands
                IN EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'delivery_begin_restore could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    SELECT COALESCE(max(r.restore_generation), 1) INTO newest FROM public.delivery_restores r;
    IF p_restore_generation <= newest THEN
        RAISE EXCEPTION 'restore generation % is not above the newest recorded, %', p_restore_generation, newest
            USING ERRCODE = 'LD021';
    END IF;
    INSERT INTO public.delivery_restores (restore_generation, history_complete)
    VALUES (p_restore_generation, p_history_complete);
    PERFORM set_config('loop_runtime.delivery_restore', 'on', true);
    UPDATE public.delivery_environments e
    SET recovery_mode = CASE WHEN p_history_complete THEN 'recovering' ELSE 'recovery_required' END
    WHERE e.deleted_at IS NULL;
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.state = 'pending';
    PERFORM set_config('loop_runtime.delivery_restore', 'off', true);
END
$$;

REVOKE ALL ON FUNCTION delivery_begin_restore(BIGINT, BOOLEAN) FROM PUBLIC;

-- No command of an environment out of Serving, whoever records it. The environment's row
-- is read FOR SHARE, so an insert either commits before the restore changes the row or
-- reads the row the restore left.
CREATE FUNCTION delivery_commands_restore_fence() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    mode TEXT;
BEGIN
    SELECT e.recovery_mode INTO mode FROM public.delivery_environments e
    WHERE e.environment_uid = NEW.environment_uid
    FOR SHARE;
    IF mode IS DISTINCT FROM 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no command until recovery ends', NEW.environment_uid, COALESCE(mode, 'no visible row')
            USING ERRCODE = 'LD020';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER delivery_commands_restore_fence BEFORE INSERT ON delivery_commands
    FOR EACH ROW EXECUTE FUNCTION delivery_commands_restore_fence();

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
    PERFORM public.delivery_worker_call_alone('delivery_record_revision');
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
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    -- A restored database decides nothing until recovery compared it with the cell: not
    -- even the replay of an operation, which the restore may have lost.
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no revision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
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
DECLARE
    env public.delivery_environments;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_settle_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_settle_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- The environment's row first, whatever operation it runs, so the mode and the
    -- operation are judged on the row this transaction then writes.
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF FOUND AND env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation settles until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF NOT FOUND OR env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
    UPDATE public.delivery_environments e
    SET inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.environment_uid = env.environment_uid;
END
$$;

COMMIT;
