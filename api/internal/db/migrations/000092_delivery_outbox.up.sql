-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The delivery outbox of the cell delivery path (#1094, phase 5 of #1062; the protocol is
-- formal/delivery/DeliveryProtocol.tla and AckAttempt.tla).
--
-- delivery_environments gives each environment an immutable UUID and holds its revision
-- counter, its placement epoch and the operation in flight. No role that serves requests
-- or agents may delete a row: recreating an environment with the same name gets a new
-- UUID, and the counters of the old one stay.
--
-- delivery_revisions holds each delivery revision with its normalized snapshot. A revision
-- is immutable: no role that serves requests or agents may update or delete it. The
-- operation that asked for it is idempotent by operation_id within the environment.
--
-- delivery_commands is the outbox: what a cell must write for a revision. A revision, its
-- snapshot and its command are written in one transaction, under the environment's row
-- lock, and a new operation starts only when the previous one settled. A cell's agent
-- claims a pending command under a lease; the claim has its own identity, and only the
-- current, unexpired claim may defer or fail the command. A claim found expired loses its
-- identity for good. Leases are measured on the database's clock. A new revision
-- supersedes the pending command of the same environment and cell: at most one command
-- per environment and cell is pending. Time only decides when a claim may be taken again;
-- it never confirms anything.
--
-- Threat model. The schema's owner is trusted. The roles that serve requests and agents
-- reach these tables only through the functions below: they may read the rows their
-- policies show and execute the functions granted to them, and write nothing directly.
-- Each function holds the rules of its transition, so whatever sequence of calls a
-- serving role makes, the protocol's order holds. The triggers are a second net under the
-- functions.

BEGIN;

CREATE TABLE delivery_environments (
    environment_uid         UUID        PRIMARY KEY DEFAULT gen_random_uuid()
                            CHECK (environment_uid <> '00000000-0000-0000-0000-000000000000'),
-- No foreign key to tenants: the counters must outlive the rows a deletion removes.
    tenant_id               TEXT        NOT NULL,
    project_id              TEXT        NOT NULL,
    environment             TEXT        NOT NULL,
    cell_id                 TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch         BIGINT      NOT NULL DEFAULT 1 CHECK (placement_epoch >= 1),
    last_revision           BIGINT      NOT NULL DEFAULT 0 CHECK (last_revision >= 0),
-- The operation whose revision has no terminal decision yet.
    inflight_operation_id   UUID,
    inflight_operation_kind TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at              TIMESTAMPTZ,
    CONSTRAINT delivery_environments_inflight_pair
        CHECK ((inflight_operation_id IS NULL) = (inflight_operation_kind IS NULL)),
    CONSTRAINT delivery_environments_uid_tenant UNIQUE (environment_uid, tenant_id)
);

-- One live environment per name; a deleted one keeps its row and its counters.
CREATE UNIQUE INDEX uq_delivery_environments_live
    ON delivery_environments (tenant_id, project_id, environment)
    WHERE deleted_at IS NULL;

CREATE TABLE delivery_revisions (
    environment_uid UUID        NOT NULL,
    revision        BIGINT      NOT NULL CHECK (revision >= 1),
    tenant_id       TEXT        NOT NULL,
    placement_epoch BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    cell_id         TEXT        NOT NULL,
    operation_id    UUID        NOT NULL CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
    operation_kind  TEXT        NOT NULL CHECK (operation_kind IN (
        'deploy', 'rollback', 'promote', 'scale', 'domain', 'pause', 'resume',
        'remove_app', 'compensation', 'move', 'delete', 'run_definition')),
-- The canonical digest of what the operation asked for: the same operation_id with
-- another digest is a different request and is refused.
    request_digest  TEXT        NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    snapshot        BYTEA       NOT NULL,
    snapshot_digest TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, revision),
    CONSTRAINT delivery_revisions_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT delivery_revisions_operation UNIQUE (environment_uid, operation_id),
    CONSTRAINT delivery_revisions_snapshot_digest CHECK (snapshot_digest = encode(sha256(snapshot), 'hex')),
-- What a command must match of the revision it carries.
    CONSTRAINT delivery_revisions_command_key
        UNIQUE (environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest)
);

CREATE TABLE delivery_commands (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid()
                     CHECK (id <> '00000000-0000-0000-0000-000000000000'),
    tenant_id        TEXT        NOT NULL,
    environment_uid  UUID        NOT NULL,
-- The cell the command is for. An apply goes to the revision's cell; a retirement goes to
-- a cell the environment left.
    cell_id          TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch  BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    revision         BIGINT      NOT NULL CHECK (revision >= 1),
    revision_cell_id TEXT        NOT NULL,
    kind             TEXT        NOT NULL CHECK (kind IN ('apply', 'retire')),
    snapshot_digest  TEXT        NOT NULL,
    state            TEXT        NOT NULL DEFAULT 'pending'
                     CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed')),
-- The current claim: its identity and when it stops being current. A claim that passed
-- claim_expires_at can be replaced by a new one and has no authority left.
    claim_id         UUID        CHECK (claim_id <> '00000000-0000-0000-0000-000000000000'),
    claim_expires_at TIMESTAMPTZ,
    attempts         INTEGER     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error       TEXT        NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at     TIMESTAMPTZ,
    CONSTRAINT delivery_commands_claim_pair CHECK ((claim_id IS NULL) = (claim_expires_at IS NULL)),
    CONSTRAINT delivery_commands_completed CHECK ((state = 'pending') = (completed_at IS NULL)),
    CONSTRAINT delivery_commands_revision
        FOREIGN KEY (environment_uid, revision, tenant_id, placement_epoch, revision_cell_id, snapshot_digest)
        REFERENCES delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_commands_apply_cell CHECK (kind <> 'apply' OR cell_id = revision_cell_id),
    CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind)
);

-- At most one pending command per environment and cell: the newest one recorded.
CREATE UNIQUE INDEX uq_delivery_commands_pending
    ON delivery_commands (environment_uid, cell_id)
    WHERE state = 'pending';

-- A cell's agent takes its due commands.
CREATE INDEX idx_delivery_commands_due
    ON delivery_commands (cell_id, next_attempt_at)
    WHERE state = 'pending';

-- The second net under the functions: the database holds the protocol's order on every
-- write. A command that left pending never changes again (no reopening a superseded or
-- failed command, whose successor may already have left pending too), a command keeps its identity and key, its attempts
-- only grow, and a command that leaves pending as superseded or failed loses its claim.
-- An environment's revision counter and placement epoch only grow, so a new revision is
-- always newer than every one recorded before it.
CREATE FUNCTION delivery_commands_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE TRIGGER delivery_commands_guard BEFORE UPDATE ON delivery_commands
    FOR EACH ROW EXECUTE FUNCTION delivery_commands_guard();

CREATE FUNCTION delivery_environments_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.last_revision < OLD.last_revision THEN
        RAISE EXCEPTION 'delivery environment % revision counter only grows (% to %)',
            OLD.environment_uid, OLD.last_revision, NEW.last_revision USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.placement_epoch < OLD.placement_epoch THEN
        RAISE EXCEPTION 'delivery environment % placement epoch only grows (% to %)',
            OLD.environment_uid, OLD.placement_epoch, NEW.placement_epoch USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER delivery_environments_guard BEFORE UPDATE ON delivery_environments
    FOR EACH ROW EXECUTE FUNCTION delivery_environments_guard();

ALTER TABLE delivery_environments ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_environments FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_revisions FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;

CREATE POLICY delivery_environments_tenant_isolation ON delivery_environments
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_revisions_tenant_isolation ON delivery_revisions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_commands_tenant_isolation ON delivery_commands
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The transitions. Each runs as the schema's owner (SECURITY DEFINER) with a fixed
-- search_path, so a serving role writes only what the function writes. Row security binds
-- the owner too, and decides by the role that connected (session_user, which no serving
-- role can change): called by the request role, a function sees the tenant the connection
-- is scoped to (app.tenant_id); called by the worker role, which serves the cells' agents
-- and the platform's own operations, it sees every tenant, as the worker's own reads do.
--
-- The functions raise these errors, which the outbox maps to its own:
--   LD001 the environment is not live in the caller's scope
--   LD002 the operation ID already recorded another request
--   LD003 another operation of the environment is in flight
--   LD004 the operation to settle is not the one in flight
--   LD005 the outbox does not carry this operation kind
--   LD006 a NULL argument, a claim without a positive lease or batch, or a negative retry
--         delay
-- Every function refuses a NULL argument before it reads anything, and every predicate that
-- grants authority is written to fail closed: in SQL a comparison with NULL is neither true
-- nor false, and a rule that only refuses on true would let it through.
CREATE POLICY delivery_environments_worker_functions ON delivery_environments TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY delivery_revisions_worker_functions ON delivery_revisions TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY delivery_commands_worker_functions ON delivery_commands TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- Gives the environment its UUID, or returns the live one with the same name. The cell
-- only places a new environment; a live one keeps its own.
CREATE FUNCTION delivery_register_environment(p_tenant_id TEXT, p_project_id TEXT, p_environment TEXT, p_cell_id TEXT)
RETURNS SETOF public.delivery_environments
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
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

-- Records the next revision of the environment and the command that delivers it to the
-- environment's cell, under the environment's row lock, in the caller's transaction. A
-- request whose operation ID already recorded a revision gets that revision back
-- (replayed) when its kind and digest match, and LD002 when they do not. Otherwise a new
-- operation starts only when no other is in flight (LD003; the model's Deploy needs Idle):
-- the revision is the counter's next value, the operation becomes the one in flight, and
-- its command supersedes the environment's older pending command for the same cell.
CREATE FUNCTION delivery_record_revision(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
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

-- The operation in flight reached its terminal decision; the environment admits the next
-- one. Settling an operation that is not in flight raises LD004 and changes nothing.
CREATE FUNCTION delivery_settle_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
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

-- The agent of the cell takes up to p_batch due commands that no current claim holds,
-- across tenants. Each claim gets a new identity; the previous one has no authority left.
-- A claim moves the command's next attempt to the claim's expiry, one reading of the
-- database's clock, so a claimed command is due again only once its claim has expired,
-- and then behind the commands that waited. A command another transaction holds is
-- skipped, never waited for. The batch is chosen once, as an array, so the statement
-- never takes more than p_batch commands.
CREATE FUNCTION delivery_claim_commands(p_cell_id TEXT, p_lease_seconds FLOAT8, p_batch INTEGER)
RETURNS TABLE (id UUID, tenant_id TEXT, environment_uid UUID, cell_id TEXT, placement_epoch BIGINT,
    revision BIGINT, kind TEXT, snapshot_digest TEXT, claim_id UUID, claim_expires_at TIMESTAMPTZ,
    attempts INTEGER, operation_id UUID, operation_kind TEXT, snapshot BYTEA)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
BEGIN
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

-- Judges a claim on a command of the cell: the row is locked first, so the claim's expiry
-- is read on the database's clock with the row held. Returns the command when the claim
-- is its current, unexpired claim and the command is pending, and nothing otherwise. A
-- claim found expired loses its identity for good: the drop is part of the statement the
-- caller commits.
CREATE FUNCTION delivery_current_claim(p_cell_id TEXT, p_id UUID, p_claim_id UUID)
RETURNS public.delivery_commands
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    -- Fails closed: a NULL anywhere, a command with no claim or no expiry, is no claim.
    IF NOT COALESCE(FOUND AND cmd.state = 'pending' AND cmd.claim_id = p_claim_id
                    AND cmd.claim_expires_at IS NOT NULL, false) THEN
        RETURN NULL;
    END IF;
    IF cmd.claim_expires_at <= clock_timestamp() THEN
        UPDATE public.delivery_commands c
        SET claim_id = NULL, claim_expires_at = NULL, updated_at = clock_timestamp()
        WHERE c.id = p_id;
        RETURN NULL;
    END IF;
    RETURN cmd;
END
$$;

-- The current claim gives the command back, to be taken again after p_retry_seconds.
-- Returns false, changing nothing but an expired claim's drop, for any other claim.
CREATE FUNCTION delivery_defer_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID, p_retry_seconds FLOAT8, p_last_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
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

-- The current claim ends the command with an error no retry can fix; the guard trigger
-- drops the claim. Returns false, changing nothing but an expired claim's drop, for any
-- other claim.
CREATE FUNCTION delivery_fail_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID, p_last_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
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

-- Privileges. 000062 grants the request role SELECT, INSERT, UPDATE and DELETE on every new
-- table by default, and 000063 the same to loop_console; PUBLIC may execute every new
-- function. All of it is taken back. The serving roles read the rows their policies show
-- and execute the functions of their part: the request role records and settles under the
-- tenant's scope; the worker role, which serves the cells' agents across tenants with the
-- cell bound by each call, also claims, defers and fails. delivery_current_claim is a step
-- of Defer and Fail and is executed by no serving role.
REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM PUBLIC;
REVOKE ALL ON FUNCTION delivery_register_environment(TEXT, TEXT, TEXT, TEXT),
    delivery_record_revision(TEXT, UUID, UUID, TEXT, TEXT, BYTEA),
    delivery_settle_operation(TEXT, UUID, UUID),
    delivery_claim_commands(TEXT, FLOAT8, INTEGER),
    delivery_current_claim(TEXT, UUID, UUID),
    delivery_defer_command(TEXT, UUID, UUID, FLOAT8, TEXT),
    delivery_fail_command(TEXT, UUID, UUID, TEXT),
    delivery_commands_guard(), delivery_environments_guard()
    FROM PUBLIC;
REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_runtime_worker;
GRANT SELECT ON delivery_environments, delivery_revisions, delivery_commands TO loop_runtime_worker;
GRANT EXECUTE ON FUNCTION delivery_register_environment(TEXT, TEXT, TEXT, TEXT),
    delivery_record_revision(TEXT, UUID, UUID, TEXT, TEXT, BYTEA),
    delivery_settle_operation(TEXT, UUID, UUID),
    delivery_claim_commands(TEXT, FLOAT8, INTEGER),
    delivery_defer_command(TEXT, UUID, UUID, FLOAT8, TEXT),
    delivery_fail_command(TEXT, UUID, UUID, TEXT)
    TO loop_runtime_worker;
CREATE POLICY delivery_environments_worker_cross_tenant ON delivery_environments
    FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY delivery_revisions_worker_cross_tenant ON delivery_revisions
    FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY delivery_commands_worker_cross_tenant ON delivery_commands
    FOR SELECT TO loop_runtime_worker USING (true);

-- The request role and loop_console exist where the role split is provisioned.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_environments, delivery_revisions, delivery_commands TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_register_environment(TEXT, TEXT, TEXT, TEXT), '
             || 'delivery_record_revision(TEXT, UUID, UUID, TEXT, TEXT, BYTEA), '
             || 'delivery_settle_operation(TEXT, UUID, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
