-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_reason_code_fits from delivery_refusal_reason_codes
-- replaces function delivery_operations_guard from delivery_pending_operations
-- replaces function delivery_revisions_operation_guard from delivery_pending_operations
-- replaces function delivery_terminal_event_type from delivery_operations
-- replaces function delivery_operations_name_a_release from delivery_operation_release
-- replaces trigger delivery_operations_name_a_release on delivery_operations from delivery_operation_release
-- replaces function delivery_record_operation_end from delivery_operation_release
-- replaces function delivery_start_pending_operation from delivery_pending_operations
-- replaces function delivery_finish_operation from delivery_pending_operations
-- replaces function delivery_cancel from delivery_pending_operations
-- replaces function delivery_begin_operation from delivery_operations
-- replaces function delivery_request_operation from delivery_pending_operations

-- Configuration changes as delivery operations, and the render of an operation when it
-- starts (§3.1 of the operator plan, B24, #1628; formal/delivery/PendingConfiguration.tla).
--
-- Kinds. A deploy, rollback or promote carries a release. A scale, pause, resume or domain
-- change carries a configuration (the JSON object its caller recorded, which the database
-- never reads) and no release. Each change of configuration takes the next number of its
-- environment's configuration_version, its configuration_seq: the order of the changes, and
-- the version a render was made with.
--
-- Sets. An operation and the changes folded into it (folded_into_operation_id) are one set,
-- applied as one revision. The rules, as the model checks them:
--   - a change asked for while a deploy starts folds into that deploy, even with another
--     deploy waiting; with a deploy pending it folds into the pending one; with a set of
--     changes pending it joins that set, and carries it when the set's carrier is of its own
--     kind; with nothing pending it waits as a set of its own;
--   - inside a set, a change supersedes only the change of its own kind;
--   - a newer deploy supersedes a pending deploy and takes its folded changes, and folds a
--     pending set of changes whole;
--   - a set that succeeds ends every member as succeeded. A set whose apply fails (a set of
--     changes, or a deploy that names the kind whose change failed) fails every member with
--     the same cause. A deploy that fails or is cancelled for any other reason hands its
--     changes on: to the pending set, where a change of the same kind supersedes the older
--     one, or, with none pending, as a set of their own that starts next;
--   - every terminal transition starts the pending set: none supersedes it;
--   - a configuration change is never cancelled: a newer change of its kind replaces it.
--
-- Render. An operation becomes starting when it is the next one to run: in flight, with no
-- revision. The API's decision worker reads its render input (delivery_render_input), renders
-- the snapshot and records it (delivery_render_operation) under the environment's lock, which
-- checks the operation is still the one starting and that its changes did not move while it
-- rendered; a render that cannot be made fails the operation (delivery_fail_render). A
-- deploy renders its release with the newest change of each kind; a set of changes renders
-- the release that is served with the changes the active revision carries and the set's own.
-- Each revision records the changes it carries (rendered_configuration, kind to operation),
-- so a later set builds on what the cell serves, a failed value included when a deploy carried
-- it to success.
--
-- A deploy, rollback or promote asked for with a snapshot records the configuration version
-- it was rendered with. It starts with that snapshot, at once or when its turn comes, only
-- while that version is the environment's; otherwise it starts as starting and is rendered
-- again. A caller that renders no configuration passes version 0, which holds as long as the
-- environment never had a change of configuration.
--
-- Events: <kind>.<transition>, a promote reporting deploy.*; a change's payload carries its
-- configuration, and a member's names the set's revision and carrier.
--
-- delivery_operations_name_a_release now depends on the kind: a deploy, rollback or promote
-- names a release of its environment that exists (LD037, LD036); a change of configuration
-- names none (LD006) and its environment is live when its transaction commits (LD001).
--
-- New errors:
--   LD039 a direct start (delivery_begin_operation) in an environment whose configuration
--         changed: its snapshot cannot carry the changes; ask with delivery_request_operation
--   LD005 now also the cancellation of a configuration change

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
                RAISE EXCEPTION 'delivery_configuration_operations could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

CREATE FUNCTION delivery_is_configuration_kind(p_operation_kind TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT p_operation_kind IN ('scale', 'pause', 'resume', 'domain')
$$;

ALTER TABLE delivery_environments
    ADD COLUMN configuration_version BIGINT NOT NULL DEFAULT 0 CHECK (configuration_version >= 0);

ALTER TABLE delivery_operations
    ALTER COLUMN release_id DROP NOT NULL,
    DROP CONSTRAINT delivery_operations_release_id_check,
    DROP CONSTRAINT delivery_operations_operation_kind_check,
    DROP CONSTRAINT delivery_operations_state_check,
    DROP CONSTRAINT delivery_operations_finished,
    DROP CONSTRAINT delivery_operations_pending,
    ADD COLUMN configuration JSONB NOT NULL DEFAULT '{}'
        CHECK (jsonb_typeof(configuration) = 'object' AND octet_length(configuration::text) <= 65536),
    ADD COLUMN configuration_seq BIGINT CHECK (configuration_seq >= 1),
    ADD COLUMN snapshot_configuration_version BIGINT CHECK (snapshot_configuration_version >= 0),
    ADD COLUMN rendered_configuration JSONB CHECK (jsonb_typeof(rendered_configuration) = 'object'),
    ADD COLUMN folded_into_operation_id UUID,
    ADD COLUMN starting_at TIMESTAMPTZ,
    ADD CONSTRAINT delivery_operations_operation_kind_check
        CHECK (operation_kind IN ('deploy', 'rollback', 'promote', 'scale', 'pause', 'resume', 'domain')),
-- A release for each kind that carries one, none for a change of configuration, which
-- carries a configuration and its place in the environment's order of changes.
    ADD CONSTRAINT delivery_operations_release_of_kind
        CHECK (delivery_is_configuration_kind(operation_kind) = (release_id IS NULL)
               AND (release_id IS NULL OR (release_id <> '' AND octet_length(release_id) <= 128))
               AND delivery_is_configuration_kind(operation_kind) = (configuration_seq IS NOT NULL)
               AND delivery_is_configuration_kind(operation_kind) = (configuration <> '{}')),
    ADD CONSTRAINT delivery_operations_state_check
        CHECK (state IN ('pending', 'starting', 'in_flight', 'succeeded', 'failed', 'cancelled', 'superseded')),
    ADD CONSTRAINT delivery_operations_finished
        CHECK ((state IN ('pending', 'starting', 'in_flight')) = (finished_at IS NULL)
               AND (state IN ('pending', 'starting', 'in_flight')) = (terminal_event_key IS NULL)
               AND (state IN ('pending', 'starting', 'in_flight')) = (terminal_event_id IS NULL)),
    ADD CONSTRAINT delivery_operations_member
        CHECK ((folded_into_operation_id IS NULL OR delivery_is_configuration_kind(operation_kind))
               AND folded_into_operation_id IS DISTINCT FROM operation_id
               AND (state NOT IN ('starting', 'in_flight') OR folded_into_operation_id IS NULL)),
-- The carrier is an operation of the same environment. Deferred: a deploy that folds a
-- pending set names its carrier before the deploy's row is written.
    ADD CONSTRAINT delivery_operations_folded_into
        FOREIGN KEY (environment_uid, folded_into_operation_id)
        REFERENCES delivery_operations (environment_uid, operation_id) ON DELETE RESTRICT
        DEFERRABLE INITIALLY DEFERRED;

-- Only the carrier of a set waits as the environment's pending operation.
DROP INDEX delivery_operations_one_pending;
CREATE UNIQUE INDEX delivery_operations_one_pending ON delivery_operations (environment_uid)
    WHERE state = 'pending' AND folded_into_operation_id IS NULL;
CREATE INDEX delivery_operations_members ON delivery_operations (environment_uid, folded_into_operation_id)
    WHERE folded_into_operation_id IS NOT NULL AND state = 'pending';
CREATE UNIQUE INDEX delivery_operations_configuration_order ON delivery_operations
    (environment_uid, operation_kind, configuration_seq) WHERE configuration_seq IS NOT NULL;

-- What the operations recorded before this migration carry: every revision carries no change
-- of configuration, and a pending snapshot was rendered with none (version 0). The owner sees
-- every row only with the forced row security set aside; the guard would refuse to touch an
-- operation that ended.
ALTER TABLE delivery_operations NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_operations DISABLE TRIGGER delivery_operations_guard;
UPDATE delivery_operations SET rendered_configuration = '{}' WHERE revision IS NOT NULL;
UPDATE delivery_operations SET snapshot_configuration_version = 0 WHERE pending_snapshot IS NOT NULL;
ALTER TABLE delivery_operations ENABLE TRIGGER delivery_operations_guard;
ALTER TABLE delivery_operations FORCE ROW LEVEL SECURITY;

-- A pending deploy may hold the snapshot it was asked with, and the version it was rendered
-- with. An operation in flight holds its revision and the changes it carries; a starting one
-- holds neither. A member of a set holds no revision: the set's carrier holds it. A member is
-- a change of configuration, and the carrier of a set that runs is a member of none.
ALTER TABLE delivery_operations
    ADD CONSTRAINT delivery_operations_pending
        CHECK ((pending_snapshot IS NULL OR (state = 'pending' AND snapshot_configuration_version IS NOT NULL))
               AND (state <> 'pending' OR request_digest IS NOT NULL)
               AND (state NOT IN ('pending', 'starting', 'superseded') OR revision IS NULL)
               AND (state <> 'in_flight' OR revision IS NOT NULL)
               AND (state <> 'succeeded' OR ((revision IS NULL) = (folded_into_operation_id IS NOT NULL)))
               AND (revision IS NULL) = (rendered_configuration IS NULL)
               AND (state <> 'starting' OR starting_at IS NOT NULL)
               AND (state = 'superseded') = (superseded_by IS NOT NULL));

CREATE OR REPLACE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE p_transition
        WHEN 'pending' THEN p_reason_code = ''
        WHEN 'starting' THEN p_reason_code = ''
        WHEN 'in_flight' THEN p_reason_code = ''
        WHEN 'succeeded' THEN p_reason_code = ''
        WHEN 'failed' THEN p_reason_code IN ('SYNC_TIMEOUT',
            'HEALTH_PROBE_FAILED',
            'IMAGE_PULL_FAILED',
            'ACTIVATION_FAILED',
            'SECRET_SYNC_FAILED',
            'DELIVERY_FAILED',
            'DELIVERY_TIMEOUT',
            'RELEASE_TIMEOUT',
            'ANALYSIS_FAILED',
            'POD_UNHEALTHY',
            'USER_ABORTED',
            'PROGRESS_DEADLINE_EXCEEDED',
            'BUILD_FAILED',
            'BUILD_TIMEOUT',
            'SOURCE_UNAVAILABLE',
            'APP_SPEC_INVALID',
            'BUILD_SUBMIT_FAILED',
            'BUILD_LOST',
            'IMAGE_SIZE_EXCEEDED',
            'CELL_CAPACITY_EXCEEDED',
            'MANIFEST_RENDER_FAILED',
            'PLATFORM_ERROR',
            'ENVIRONMENT_RECOVERING',
            'DELIVERY_OPERATION_CONFLICT')
        WHEN 'cancelled' THEN p_reason_code = 'CANCELLED_BY_USER'
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

-- An operation that ended never changes again and keeps its identity. A pending one starts,
-- moves from one set to another, or ends; a starting one takes its revision or ends; one in
-- flight ends. Only the render, from starting, records a revision under an operation that
-- exists, and a pending snapshot never changes.
CREATE OR REPLACE FUNCTION delivery_operations_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state NOT IN ('pending', 'starting', 'in_flight') THEN
        RAISE EXCEPTION 'delivery operation % ended as % and never changes again', OLD.operation_id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.environment_uid, NEW.operation_id, NEW.tenant_id, NEW.operation_kind, NEW.release_id,
        NEW.source_environment_uid, NEW.correlation_id, NEW.created_at, NEW.request_digest,
        NEW.configuration, NEW.configuration_seq, NEW.snapshot_configuration_version)
       IS DISTINCT FROM
       (OLD.environment_uid, OLD.operation_id, OLD.tenant_id, OLD.operation_kind, OLD.release_id,
        OLD.source_environment_uid, OLD.correlation_id, OLD.created_at, OLD.request_digest,
        OLD.configuration, OLD.configuration_seq, OLD.snapshot_configuration_version)
       OR (NEW.revision IS DISTINCT FROM OLD.revision
           AND NOT (OLD.revision IS NULL AND NEW.state = 'in_flight'
                    AND (OLD.state = 'starting'
                         OR (OLD.state = 'pending' AND OLD.pending_snapshot IS NOT NULL))))
       OR (NEW.rendered_configuration IS DISTINCT FROM OLD.rendered_configuration AND OLD.rendered_configuration IS NOT NULL)
       OR (OLD.state IN ('starting', 'in_flight') AND NEW.state IN ('pending', 'starting') AND NEW.state <> OLD.state)
       OR (NEW.folded_into_operation_id IS DISTINCT FROM OLD.folded_into_operation_id AND OLD.state <> 'pending')
       OR (NEW.starting_at IS DISTINCT FROM OLD.starting_at AND NOT (OLD.state = 'pending' AND NEW.state = 'starting'))
       OR (NEW.state = 'pending' AND NEW.pending_snapshot IS DISTINCT FROM OLD.pending_snapshot) THEN
        RAISE EXCEPTION 'delivery operation % keeps its identity', OLD.operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- A revision never takes the ID of an operation that ended. It takes the ID of an operation
-- row only when the operation starts: rendered from starting, or a pending deploy with its own
-- snapshot, and then only while the environment's configuration is the one that snapshot was
-- rendered with. A start compiled before this migration therefore fails instead of carrying a
-- snapshot that misses a change of configuration.
CREATE OR REPLACE FUNCTION delivery_revisions_operation_guard() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    op public.delivery_operations;
BEGIN
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = NEW.environment_uid AND o.operation_id = NEW.operation_id;
    IF NOT FOUND OR op.state = 'starting' THEN
        RETURN NEW;
    END IF;
    IF op.state = 'pending' AND op.pending_snapshot IS NOT NULL AND op.snapshot_configuration_version = (
        SELECT e.configuration_version FROM public.delivery_environments e WHERE e.environment_uid = NEW.environment_uid) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'operation % of environment % was recorded as an operation that is %, not a revision it may take now',
        NEW.operation_id, NEW.environment_uid, op.state USING ERRCODE = 'LD002';
END
$$;

-- The terminal event type of each kind and transition: a promote reports a deploy of its
-- target, every other kind itself.
CREATE OR REPLACE FUNCTION delivery_terminal_event_type(p_operation_kind TEXT, p_transition TEXT)
RETURNS TEXT
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE p_operation_kind
        WHEN 'promote' THEN 'deploy.'
        ELSE p_operation_kind || '.'
    END || p_transition
$$;

-- A deploy, rollback or promote names a release of its environment that exists; a change of
-- configuration names none, and its environment is live. Checked when the transaction
-- commits, as 000114 explains.
CREATE OR REPLACE FUNCTION delivery_operations_name_a_release() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    prev TEXT;
BEGIN
    IF NOT public.delivery_is_configuration_kind(NEW.operation_kind) THEN
        prev := current_setting('app.tenant_id', true);
        PERFORM set_config('app.tenant_id', NEW.tenant_id, true);
        PERFORM public.delivery_release_of(NEW.tenant_id, NEW.environment_uid, NEW.operation_id, NEW.release_id);
        PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
        RETURN NULL;
    END IF;
    IF NEW.release_id IS NOT NULL THEN
        RAISE EXCEPTION 'configuration change % of environment % names release %, which no change of configuration carries',
            NEW.operation_id, NEW.environment_uid, NEW.release_id USING ERRCODE = 'LD006';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.delivery_environments e
                   WHERE e.environment_uid = NEW.environment_uid AND e.tenant_id = NEW.tenant_id
                     AND e.deleted_at IS NULL) THEN
        RAISE EXCEPTION 'configuration change % names environment %, which is not live in tenant %',
            NEW.operation_id, NEW.environment_uid, NEW.tenant_id USING ERRCODE = 'LD001';
    END IF;
    RETURN NULL;
END
$$;

DROP TRIGGER delivery_operations_name_a_release ON delivery_operations;
CREATE CONSTRAINT TRIGGER delivery_operations_name_a_release
    AFTER INSERT ON delivery_operations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION delivery_operations_name_a_release();

-- The newest change of each kind the environment was asked for, kind to operation: what a
-- deploy renders. A change that failed stays wanted until a newer one of its kind.
CREATE FUNCTION delivery_desired_changes(p_environment_uid UUID)
RETURNS JSONB
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT COALESCE(jsonb_object_agg(d.operation_kind, d.operation_id), '{}')
    FROM (SELECT DISTINCT ON (o.operation_kind) o.operation_kind, o.operation_id
          FROM public.delivery_operations o
          WHERE o.environment_uid = p_environment_uid AND o.configuration_seq IS NOT NULL
            AND o.state NOT IN ('superseded', 'cancelled')
          ORDER BY o.operation_kind, o.configuration_seq DESC) d
$$;

-- The changes a set of changes renders: those of the active revision, with the set's own in
-- their place.
CREATE FUNCTION delivery_set_changes(p_environment_uid UUID, p_carrier UUID)
RETURNS JSONB
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT COALESCE((SELECT a.rendered_configuration FROM public.delivery_operations a
                     JOIN public.delivery_environments e ON e.environment_uid = a.environment_uid
                     WHERE a.environment_uid = p_environment_uid AND a.revision = e.active_revision), '{}')
        || COALESCE((SELECT jsonb_object_agg(m.operation_kind, m.operation_id) FROM public.delivery_operations m
                     WHERE m.environment_uid = p_environment_uid AND m.state IN ('pending', 'starting')
                       AND (m.operation_id = p_carrier OR m.folded_into_operation_id = p_carrier)), '{}')
$$;

-- The changes the operation's render carries.
CREATE FUNCTION delivery_render_changes(p_environment_uid UUID, p_operation_id UUID)
RETURNS JSONB
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE WHEN public.delivery_is_configuration_kind(o.operation_kind)
                THEN public.delivery_set_changes(p_environment_uid, p_operation_id)
                ELSE public.delivery_desired_changes(p_environment_uid) END
    FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
$$;

-- The release the environment serves: that of the newest revision of a deploy, rollback or
-- promote that succeeded. A set of changes renders it.
CREATE FUNCTION delivery_served_release(p_environment_uid UUID)
RETURNS TEXT
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT o.release_id FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'succeeded' AND o.release_id IS NOT NULL
    ORDER BY o.revision DESC LIMIT 1
$$;

-- Ends an operation's row with its terminal event: 000114's end, with the configuration of a
-- change, the set's revision and carrier for a member, and the kind whose apply failed. Not
-- executable by any role.
CREATE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_superseded_by UUID, p_failed_kind TEXT)
RETURNS BIGINT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env     public.delivery_environments;
    op      public.delivery_operations;
    carrier public.delivery_operations;
    src     public.delivery_environments;
    k       TEXT;
    ev      BIGINT;
    prev    TEXT;
    is_cfg  BOOLEAN;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    is_cfg := public.delivery_is_configuration_kind(op.operation_kind);
    k := 'delivery/' || op.environment_uid::text || '/' || op.operation_id::text || '/' || p_transition;
    IF op.folded_into_operation_id IS NOT NULL AND p_transition IN ('succeeded', 'failed') THEN
        SELECT * INTO carrier FROM public.delivery_operations c
        WHERE c.environment_uid = op.environment_uid AND c.operation_id = op.folded_into_operation_id;
    END IF;
    IF op.source_environment_uid IS NOT NULL THEN
        SELECT * INTO src FROM public.delivery_environments s WHERE s.environment_uid = op.source_environment_uid;
    END IF;
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', p_tenant_id, true);
    INSERT INTO public.platform_events (idempotency_key, event_type, tenant_id, correlation_id, payload, source)
    VALUES (k, public.delivery_terminal_event_type(op.operation_kind, p_transition), p_tenant_id, op.correlation_id,
        jsonb_strip_nulls(jsonb_build_object(
            'event', public.delivery_terminal_event_type(op.operation_kind, p_transition),
            'deploy_id', op.operation_id,
            'operation_id', op.operation_id,
            'operation', op.operation_kind,
            'project', env.project_id,
            'environment', env.environment,
            'environment_uid', env.environment_uid,
            'revision', COALESCE(op.revision, carrier.revision),
            'release_id', op.release_id,
            'source_environment', src.environment,
            'folded_into', carrier.operation_id,
            'failed_kind', p_failed_kind,
            'superseded_by', p_superseded_by,
            'status', CASE p_transition WHEN 'succeeded' THEN 'success' ELSE p_transition END,
            'reason_code', NULLIF(p_reason_code, ''),
            'reason', NULLIF(p_reason, ''),
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')))
        -- After the strip, which is recursive: a null the change asked for stays in it.
        || CASE WHEN is_cfg THEN jsonb_build_object('configuration', op.configuration) ELSE '{}'::jsonb END,
        'loop-runtime-api')
    RETURNING id INTO ev;
    IF op.operation_kind = 'deploy' THEN
        PERFORM public.delivery_end_release(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition);
    END IF;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp(),
        pending_snapshot = NULL, superseded_by = p_superseded_by,
        folded_into_operation_id = CASE WHEN p_transition IN ('succeeded', 'failed')
                                        THEN o.folded_into_operation_id END
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN ev;
END
$$;

CREATE OR REPLACE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_superseded_by UUID)
RETURNS BIGINT
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id, p_transition,
        p_reason_code, p_reason, p_superseded_by, NULL)
$$;

-- Moves the live changes of kind p_kind in the set of p_carrier out of it, superseded by
-- p_by. Not executable by any role.
CREATE FUNCTION delivery_supersede_kind_in_set(p_tenant_id TEXT, p_environment_uid UUID, p_carrier UUID,
    p_kind TEXT, p_by UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    m UUID;
BEGIN
    FOR m IN SELECT o.operation_id FROM public.delivery_operations o
             WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.operation_kind = p_kind
               AND (o.folded_into_operation_id = p_carrier
                    OR (o.operation_id = p_carrier AND o.folded_into_operation_id IS NULL))
             ORDER BY o.operation_id
    LOOP
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m, 'superseded', 'SUPERSEDED', '',
            p_by, NULL);
    END LOOP;
END
$$;

-- Makes the operation the environment's next one to run, after the caller locked the
-- environment's row and ended the operation in flight. A deploy, rollback or promote holding
-- a snapshot rendered with the environment's configuration version records its revision and
-- command at once; any other operation is starting, for the decision worker to render. Not
-- executable by any role.
CREATE FUNCTION delivery_start_operation(p_environment_uid UUID, p_operation_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    rev public.delivery_revisions;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    UPDATE public.delivery_environments e SET pending_operation_id = NULL
    WHERE e.environment_uid = p_environment_uid;
    IF op.pending_snapshot IS NOT NULL AND op.snapshot_configuration_version = env.configuration_version THEN
        rev := public.delivery_append_revision(p_environment_uid, op.operation_id, op.operation_kind,
            op.request_digest, op.pending_snapshot);
        UPDATE public.delivery_operations o
        SET state = 'in_flight', revision = rev.revision, pending_snapshot = NULL,
            rendered_configuration = public.delivery_desired_changes(p_environment_uid)
        WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
        RETURN;
    END IF;
    UPDATE public.delivery_environments e
    SET inflight_operation_id = op.operation_id, inflight_operation_kind = op.operation_kind
    WHERE e.environment_uid = p_environment_uid;
    UPDATE public.delivery_operations o
    SET state = 'starting', starting_at = clock_timestamp(), pending_snapshot = NULL
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
END
$$;

-- 000113's start of the pending operation, which now starts the pending set's carrier through
-- delivery_start_operation. Returns NULL when none waits.
CREATE OR REPLACE FUNCTION delivery_start_pending_operation(p_environment_uid UUID)
RETURNS UUID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    next_op UUID;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'a terminal transition runs under READ COMMITTED, not %: an older snapshot misses the operation that waits',
            current_setting('transaction_isolation') USING ERRCODE = 'LD035';
    END IF;
    SELECT o.operation_id INTO next_op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    PERFORM public.delivery_start_operation(p_environment_uid, next_op);
    RETURN next_op;
END
$$;

-- The terminal transition, in the caller's transaction (000106, 000113), for an operation in
-- flight or starting. A starting operation has no revision: the caller names none
-- (p_expected_revision NULL), and only a failure or a cancellation ends it. p_failed_kind
-- names the kind of the change whose apply failed, for a failure of a deploy because of a
-- change it carries; a set of changes fails on its apply whatever the cause. The members of
-- the set end, or are handed on, as the header of this migration says; then the pending set starts.
CREATE FUNCTION delivery_finish_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_expected_revision BIGINT, p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_failed_kind TEXT)
RETURNS TABLE (outcome TEXT, event_id BIGINT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env      public.delivery_environments;
    op       public.delivery_operations;
    rev      public.delivery_revisions;
    pend     public.delivery_operations;
    m        public.delivery_operations;
    x        UUID;
    h        UUID;
    ev       BIGINT;
    by_apply BOOLEAN;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_transition, p_reason_code, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_finish_operation takes no NULL argument but the revision of a starting operation and the failed kind'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_transition NOT IN ('succeeded', 'failed', 'cancelled')
       OR NOT public.delivery_reason_code_fits(p_transition, p_reason_code)
       OR (p_transition = 'succeeded' AND p_reason <> '')
       OR octet_length(p_reason) > 1024
       OR (p_failed_kind IS NOT NULL AND (p_transition <> 'failed' OR NOT public.delivery_is_configuration_kind(p_failed_kind))) THEN
        RAISE EXCEPTION 'delivery_finish_operation: transition % does not take reason code % or failed kind %, a success takes no reason, and a reason is at most 1024 bytes',
            p_transition, p_reason_code, p_failed_kind USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation ends until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF op.revision IS DISTINCT FROM p_expected_revision THEN
        RAISE EXCEPTION 'operation % of environment % recorded revision %, not %', p_operation_id,
            p_environment_uid, op.revision, p_expected_revision USING ERRCODE = 'LD031';
    END IF;
    IF op.state NOT IN ('pending', 'starting', 'in_flight') THEN
        IF op.state = p_transition AND op.reason_code = p_reason_code THEN
            RETURN QUERY SELECT 'replayed'::text, op.terminal_event_id;
            RETURN;
        END IF;
        RAISE EXCEPTION 'operation % of environment % ended as % (%), not % (%)', p_operation_id,
            p_environment_uid, op.state, op.reason_code, p_transition, p_reason_code USING ERRCODE = 'LD031';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
    -- An operation fails on the apply of a change it carries, and of no other: one folded
    -- into it, or one its render carried (a change wanted since an earlier revision).
    IF p_failed_kind IS NOT NULL AND NOT COALESCE(op.rendered_configuration ? p_failed_kind, false) AND NOT EXISTS (
        SELECT 1 FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.operation_kind = p_failed_kind
          AND (o.operation_id = op.operation_id OR (o.folded_into_operation_id = op.operation_id AND o.state = 'pending'))) THEN
        RAISE EXCEPTION 'operation % of environment % carries no % change to fail on', p_operation_id, p_environment_uid,
            p_failed_kind USING ERRCODE = 'LD006';
    END IF;
    IF op.state = 'starting' AND p_transition = 'succeeded' THEN
        RAISE EXCEPTION 'operation % of environment % has no revision yet to succeed with', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD031';
    END IF;

    IF p_transition = 'succeeded' THEN
        SELECT * INTO rev FROM public.delivery_revisions r
        WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        IF NOT EXISTS (SELECT 1 FROM public.delivery_cell_states c
                       WHERE c.environment_uid = rev.environment_uid AND c.cell_id = rev.cell_id
                         AND c.acked_epoch = rev.placement_epoch AND c.acked_revision = rev.revision) THEN
            RAISE EXCEPTION 'revision % of environment % is not acknowledged by cell %', rev.revision,
                p_environment_uid, rev.cell_id USING ERRCODE = 'LD032';
        END IF;
        UPDATE public.delivery_environments e SET active_revision = op.revision
        WHERE e.environment_uid = env.environment_uid;
    END IF;

    -- The pending set's carrier and the members of this set, before anything is ended.
    SELECT * INTO pend FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
      AND o.folded_into_operation_id IN (op.operation_id, pend.operation_id)
    ORDER BY o.operation_id
    FOR UPDATE;

    by_apply := public.delivery_is_configuration_kind(op.operation_kind) OR p_failed_kind IS NOT NULL;
    ev := public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
        p_transition, p_reason_code, p_reason, NULL, p_failed_kind);

    FOR m IN SELECT * FROM public.delivery_operations o
             WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
               AND o.folded_into_operation_id = op.operation_id
             ORDER BY o.configuration_seq
    LOOP
        IF p_transition = 'succeeded' THEN
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                'succeeded', '', '', NULL, NULL);
        ELSIF by_apply THEN
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                p_transition, p_reason_code, p_reason, NULL, p_failed_kind);
        ELSIF pend.operation_id IS NOT NULL THEN
            -- Handed on to the pending set: a change of the same kind there is newer.
            SELECT o.operation_id INTO x FROM public.delivery_operations o
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.operation_kind = m.operation_kind
              AND (o.operation_id = pend.operation_id OR o.folded_into_operation_id = pend.operation_id);
            IF FOUND THEN
                PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                    'superseded', 'SUPERSEDED', '', x, NULL);
            ELSE
                UPDATE public.delivery_operations o SET folded_into_operation_id = pend.operation_id
                WHERE o.environment_uid = m.environment_uid AND o.operation_id = m.operation_id;
            END IF;
        ELSE
            -- With none pending, the changes start as a set of their own: the newest carries it.
            h := m.operation_id;
        END IF;
    END LOOP;
    IF h IS NOT NULL THEN
        UPDATE public.delivery_operations o
        SET folded_into_operation_id = CASE WHEN o.operation_id = h THEN NULL ELSE h END
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
          AND o.folded_into_operation_id = op.operation_id;
    END IF;

    -- The environment admits its next operation: the pending set, or the changes handed on.
    IF pend.operation_id IS NOT NULL THEN
        PERFORM public.delivery_start_pending_operation(env.environment_uid);
    ELSIF h IS NOT NULL THEN
        IF current_setting('transaction_isolation') <> 'read committed' THEN
            RAISE EXCEPTION 'a terminal transition runs under READ COMMITTED, not %', current_setting('transaction_isolation')
                USING ERRCODE = 'LD035';
        END IF;
        PERFORM public.delivery_start_operation(env.environment_uid, h);
    ELSIF public.delivery_start_pending_operation(env.environment_uid) IS NULL THEN
        UPDATE public.delivery_environments e SET inflight_operation_id = NULL, inflight_operation_kind = NULL
        WHERE e.environment_uid = env.environment_uid;
    END IF;
    RETURN QUERY SELECT 'finished'::text, ev;
END
$$;

CREATE OR REPLACE FUNCTION delivery_finish_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_expected_revision BIGINT, p_transition TEXT, p_reason_code TEXT, p_reason TEXT)
RETURNS TABLE (outcome TEXT, event_id BIGINT)
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT f.outcome, f.event_id
    FROM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, p_expected_revision,
        p_transition, p_reason_code, p_reason, NULL) AS f
$$;

-- 000113's cancellation. A configuration change is never cancelled (LD005). A pending deploy
-- ends as cancelled and its changes wait as a set of their own; one starting or in flight
-- ends through the terminal transition, which hands its changes on.
CREATE OR REPLACE FUNCTION delivery_cancel(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    h   UUID;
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
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF public.delivery_is_configuration_kind(op.operation_kind) THEN
        RAISE EXCEPTION 'operation % of environment % is a % change, which is never cancelled: a newer change of its kind replaces it',
            p_operation_id, p_environment_uid, op.operation_kind USING ERRCODE = 'LD005';
    END IF;
    IF op.state = 'pending' THEN
        PERFORM 1 FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id = op.operation_id
        ORDER BY o.operation_id
        FOR UPDATE;
        SELECT o.operation_id INTO h FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id = op.operation_id
        ORDER BY o.configuration_seq DESC LIMIT 1;
        UPDATE public.delivery_environments e SET pending_operation_id = NULL
        WHERE e.environment_uid = p_environment_uid;
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
            'cancelled', 'CANCELLED_BY_USER', '', NULL, NULL);
        -- Its changes wait as a set of their own, the newest carrying it.
        IF h IS NOT NULL THEN
            UPDATE public.delivery_operations o
            SET folded_into_operation_id = CASE WHEN o.operation_id = h THEN NULL ELSE h END
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.folded_into_operation_id = op.operation_id;
            UPDATE public.delivery_environments e SET pending_operation_id = h
            WHERE e.environment_uid = p_environment_uid;
        END IF;
        RETURN QUERY SELECT 'cancelled'::text, op.operation_id, NULL::bigint, ''::text;
        RETURN;
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    -- The operation that waits, before the commands: the finish below starts it.
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    -- A starting operation has no command; the command of a revision not acknowledged yet is
    -- not delivered any more (000107).
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = p_environment_uid AND c.revision = op.revision AND c.state = 'pending';
    PERFORM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, op.revision,
        'cancelled', 'CANCELLED_BY_USER', '', NULL);
    RETURN QUERY SELECT 'cancelled'::text, op.operation_id, op.revision, ''::text;
END
$$;

-- 000106's direct start, which takes no configuration version: refused once the environment
-- had a change of configuration (LD039), as its snapshot cannot carry it.
CREATE OR REPLACE FUNCTION delivery_begin_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA, p_release_id TEXT,
    p_source_environment_uid UUID, p_correlation_id TEXT)
RETURNS TABLE (replayed BOOLEAN, environment_uid UUID, revision BIGINT, placement_epoch BIGINT,
    cell_id TEXT, operation_id UUID, operation_kind TEXT, request_digest TEXT, snapshot_digest TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    rev RECORD;
    op  public.delivery_operations;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest,
                 p_snapshot, p_release_id) > 0 THEN
        RAISE EXCEPTION 'delivery_begin_operation takes no NULL argument but the source and the correlation'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote') THEN
        RAISE EXCEPTION 'delivery_begin_operation does not start operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    IF p_release_id = '' OR octet_length(p_release_id) > 128
       OR (p_operation_kind = 'promote') <> (p_source_environment_uid IS NOT NULL)
       OR p_source_environment_uid = p_environment_uid
       OR octet_length(p_correlation_id) > 128 THEN
        RAISE EXCEPTION 'delivery_begin_operation: an empty or long release ID, a source for a kind other than promote or none for a promote, or a long correlation ID'
            USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO rev FROM public.delivery_record_revision(p_tenant_id, p_environment_uid, p_operation_id,
        p_operation_kind, p_request_digest, p_snapshot);

    IF rev.replayed THEN
        SELECT * INTO op FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
        IF NOT COALESCE(FOUND AND op.release_id = p_release_id
                        AND op.source_environment_uid IS NOT DISTINCT FROM p_source_environment_uid, false) THEN
            RAISE EXCEPTION 'operation % of environment % recorded another release or source',
                p_operation_id, p_environment_uid USING ERRCODE = 'LD002';
        END IF;
    ELSE
        IF (SELECT e.configuration_version FROM public.delivery_environments e
            WHERE e.environment_uid = p_environment_uid) <> 0 THEN
            RAISE EXCEPTION 'environment % had a change of configuration: operation % is asked for with delivery_request_operation',
                p_environment_uid, p_operation_id USING ERRCODE = 'LD039';
        END IF;
        IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
            SELECT 1 FROM public.delivery_environments s
            WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
            RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
                USING ERRCODE = 'LD001';
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            revision, release_id, source_environment_uid, correlation_id, rendered_configuration)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, p_release_id,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), '{}');
    END IF;
    RETURN QUERY SELECT rev.replayed, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

-- Asks for an operation of an environment, in the caller's transaction (000113), now with
-- the kinds of configuration. Outcomes:
--   started   the environment ran nothing: the operation is in flight with its revision, or
--             starting, for the decision worker to render
--   pending   the environment runs another operation: this one waits, as the pending set's
--             carrier or folded into a set
--   replayed  the same operation ID was asked for with the same request: nothing changes,
--             and state says where it stands now
-- superseded_operation_ids are the operations superseded by this one so far, in the order
-- they ended. A deploy, rollback or promote passes its release and either a snapshot with the
-- configuration version it was rendered with, or neither; a change of configuration passes
-- its configuration and no release, snapshot or version. The same operation ID with another
-- kind, digest, release, source or configuration raises LD002.
DROP FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT);
CREATE FUNCTION delivery_request_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA, p_release_id TEXT,
    p_source_environment_uid UUID, p_correlation_id TEXT, p_configuration JSONB, p_configuration_version BIGINT)
RETURNS TABLE (outcome TEXT, state TEXT, revision BIGINT, superseded_operation_ids UUID[])
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env     public.delivery_environments;
    op      public.delivery_operations;
    inf     public.delivery_operations;
    pend    public.delivery_operations;
    asked   TEXT;
    rev     public.delivery_revisions;
    is_cfg  BOOLEAN;
    release TEXT := NULLIF(p_release_id, '');
    config  JSONB := COALESCE(p_configuration, '{}');
    seq     BIGINT;
    changes JSONB;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_request_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_request_operation takes no NULL tenant, environment, operation, kind or digest'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote', 'scale', 'pause', 'resume', 'domain') THEN
        RAISE EXCEPTION 'delivery_request_operation does not start operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    is_cfg := public.delivery_is_configuration_kind(p_operation_kind);
    IF p_operation_id = '00000000-0000-0000-0000-000000000000'::uuid
       OR octet_length(p_correlation_id) > 128
       OR (p_operation_kind = 'promote') <> (p_source_environment_uid IS NOT NULL)
       OR p_source_environment_uid = p_environment_uid
       OR jsonb_typeof(config) <> 'object' OR octet_length(config::text) > 65536
       OR is_cfg <> (release IS NULL) OR octet_length(release) > 128
       OR is_cfg <> (config <> '{}')
       OR (is_cfg AND (p_snapshot IS NOT NULL OR p_configuration_version IS NOT NULL))
       OR (p_snapshot IS NULL) <> (p_configuration_version IS NULL) THEN
        RAISE EXCEPTION 'delivery_request_operation: the zero operation ID, a long correlation ID, a source for a kind other than promote or none for a promote, a release, snapshot or configuration the kind does not carry, or a snapshot without its configuration version'
            USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;

    -- A repetition: the same request answers where the operation stands; another is refused.
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF FOUND THEN
        asked := op.request_digest;
        IF asked IS NULL THEN
            SELECT r.request_digest INTO asked FROM public.delivery_revisions r
            WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        END IF;
        IF NOT COALESCE(op.operation_kind = p_operation_kind AND asked = p_request_digest
                        AND op.release_id IS NOT DISTINCT FROM release
                        AND op.source_environment_uid IS NOT DISTINCT FROM p_source_environment_uid
                        AND op.configuration = config, false) THEN
            RAISE EXCEPTION 'operation % of environment % was asked for with another request', p_operation_id, p_environment_uid
                USING ERRCODE = 'LD002';
        END IF;
        RETURN QUERY SELECT 'replayed'::text, op.state, op.revision,
            ARRAY(SELECT s.operation_id FROM public.delivery_operations s
                  WHERE s.environment_uid = op.environment_uid AND s.superseded_by = op.operation_id
                  ORDER BY s.finished_at, s.operation_id);
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_revisions r
               WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % recorded a revision with another request', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD002';
    END IF;
    IF p_snapshot IS NOT NULL AND cardinality(public.delivery_required_components(p_snapshot)) > 64 THEN
        RAISE EXCEPTION 'the snapshot of operation % holds more than 64 components', p_operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.delivery_environments s
        WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
        RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;

    IF is_cfg THEN
        UPDATE public.delivery_environments e SET configuration_version = e.configuration_version + 1
        WHERE e.environment_uid = p_environment_uid
        RETURNING e.configuration_version INTO seq;
    END IF;

    IF env.inflight_operation_id IS NULL THEN
        IF p_snapshot IS NOT NULL AND p_configuration_version = env.configuration_version THEN
            changes := public.delivery_desired_changes(p_environment_uid);
            rev := public.delivery_append_revision(env.environment_uid, p_operation_id, p_operation_kind,
                p_request_digest, p_snapshot);
            INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
                revision, release_id, source_environment_uid, correlation_id, request_digest, rendered_configuration)
            VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, release,
                p_source_environment_uid, NULLIF(p_correlation_id, ''), p_request_digest, changes);
            RETURN QUERY SELECT 'started'::text, 'in_flight'::text, rev.revision, ARRAY[]::uuid[];
            RETURN;
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            release_id, source_environment_uid, correlation_id, state, request_digest, configuration,
            configuration_seq, starting_at)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, release,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), 'starting', p_request_digest, config, seq,
            clock_timestamp());
        UPDATE public.delivery_environments e
        SET inflight_operation_id = p_operation_id, inflight_operation_kind = p_operation_kind
        WHERE e.environment_uid = p_environment_uid;
        RETURN QUERY SELECT 'started'::text, 'starting'::text, NULL::bigint, ARRAY[]::uuid[];
        RETURN;
    END IF;

    SELECT * INTO inf FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = env.inflight_operation_id
    FOR UPDATE;
    SELECT * INTO pend FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
      AND o.folded_into_operation_id IN (inf.operation_id, pend.operation_id)
    ORDER BY o.operation_id
    FOR UPDATE;

    IF is_cfg AND inf.state = 'starting' AND NOT public.delivery_is_configuration_kind(inf.operation_kind) THEN
        -- The deploy has no revision yet: its render carries this change.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, inf.operation_id,
            p_operation_kind, p_operation_id);
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq, folded_into_operation_id)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq, inf.operation_id);
    ELSIF is_cfg AND pend.operation_id IS NULL THEN
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    ELSIF is_cfg AND pend.operation_kind = p_operation_kind THEN
        -- The set's carrier is of this kind: this change replaces it and carries the set.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, pend.operation_id,
            p_operation_kind, p_operation_id);
        UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
          AND o.folded_into_operation_id = pend.operation_id;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    ELSIF is_cfg THEN
        -- Into the pending deploy, or the pending set of changes of another kind.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, pend.operation_id,
            p_operation_kind, p_operation_id);
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq, folded_into_operation_id)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq, pend.operation_id);
    ELSE
        IF pend.operation_id IS NOT NULL AND NOT public.delivery_is_configuration_kind(pend.operation_kind) THEN
            -- A newer deploy supersedes the pending one and takes its changes.
            UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.folded_into_operation_id = pend.operation_id;
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, pend.operation_id,
                'superseded', 'SUPERSEDED', '', p_operation_id, NULL);
        ELSIF pend.operation_id IS NOT NULL THEN
            -- It folds the pending set of changes whole.
            UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND (o.folded_into_operation_id = pend.operation_id OR o.operation_id = pend.operation_id);
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            release_id, source_environment_uid, correlation_id, state, request_digest, pending_snapshot,
            snapshot_configuration_version)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, release,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), 'pending', p_request_digest, p_snapshot,
            p_configuration_version);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    END IF;
    RETURN QUERY SELECT 'pending'::text, 'pending'::text, NULL::bigint,
        ARRAY(SELECT s.operation_id FROM public.delivery_operations s
              WHERE s.environment_uid = p_environment_uid AND s.superseded_by = p_operation_id
              ORDER BY s.finished_at, s.operation_id);
END
$$;

-- What the decision worker renders for the environment's starting operation, or no row when
-- none starts: the release (the operation's, or the one served for a set of changes) and the
-- changes, kind to operation, with each change's configuration in the order they were asked
-- for. started_for is how long the operation has been starting, in seconds by the database's
-- clock, so the worker's render deadline does not depend on the worker's clock.
CREATE FUNCTION delivery_render_input(p_environment_uid UUID)
RETURNS TABLE (tenant_id TEXT, operation_id UUID, operation_kind TEXT, release_id TEXT, changes JSONB,
    configurations JSONB, starting_at TIMESTAMPTZ, started_for DOUBLE PRECISION)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    WITH op AS (
        SELECT o.* FROM public.delivery_operations o
        JOIN public.delivery_environments e ON e.environment_uid = o.environment_uid
            AND e.inflight_operation_id = o.operation_id
        WHERE o.environment_uid = p_environment_uid AND o.state = 'starting'
    ), ch AS (
        SELECT op.*, public.delivery_render_changes(op.environment_uid, op.operation_id) AS changes FROM op
    )
    SELECT ch.tenant_id, ch.operation_id, ch.operation_kind,
        COALESCE(ch.release_id, public.delivery_served_release(ch.environment_uid)), ch.changes,
        COALESCE((SELECT jsonb_agg(jsonb_build_object('kind', c.operation_kind, 'operation_id', c.operation_id,
                     'configuration', c.configuration) ORDER BY c.configuration_seq)
                  FROM public.delivery_operations c
                  WHERE c.environment_uid = ch.environment_uid
                    AND c.operation_id IN (SELECT v::uuid FROM jsonb_each_text(ch.changes) AS j(k, v))), '[]'),
        ch.starting_at, extract(epoch FROM now() - ch.starting_at)::double precision
    FROM ch
$$;

-- Records the render of the environment's starting operation, under the environment's lock,
-- on the worker pool. p_changes are the changes the render carries, as delivery_render_input
-- gave them. Outcomes:
--   rendered      the revision and its command are recorded; the operation is in flight
--   replayed      the operation is in flight with this render already: nothing changes
--   changed       the operation's changes moved since they were read: render again
--   not_starting  the operation is not the one starting any more
CREATE FUNCTION delivery_render_operation(p_environment_uid UUID, p_operation_id UUID, p_changes JSONB,
    p_snapshot BYTEA)
RETURNS TABLE (outcome TEXT, revision BIGINT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    rev public.delivery_revisions;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_render_operation');
    IF num_nulls(p_environment_uid, p_operation_id, p_changes, p_snapshot) > 0 THEN
        RAISE EXCEPTION 'delivery_render_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no render until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id OR op.state NOT IN ('starting', 'in_flight') THEN
        RETURN QUERY SELECT 'not_starting'::text, op.revision;
        RETURN;
    END IF;
    IF op.state = 'in_flight' THEN
        SELECT * INTO rev FROM public.delivery_revisions r
        WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        IF rev.snapshot_digest = encode(sha256(p_snapshot), 'hex') AND op.rendered_configuration = p_changes THEN
            RETURN QUERY SELECT 'replayed'::text, op.revision;
        ELSE
            RETURN QUERY SELECT 'not_starting'::text, op.revision;
        END IF;
        RETURN;
    END IF;
    IF public.delivery_render_changes(p_environment_uid, p_operation_id) IS DISTINCT FROM p_changes THEN
        RETURN QUERY SELECT 'changed'::text, NULL::bigint;
        RETURN;
    END IF;
    IF cardinality(public.delivery_required_components(p_snapshot)) > 64 THEN
        RAISE EXCEPTION 'the snapshot of operation % holds more than 64 components', p_operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    rev := public.delivery_append_revision(env.environment_uid, op.operation_id, op.operation_kind,
        op.request_digest, p_snapshot);
    UPDATE public.delivery_operations o
    SET state = 'in_flight', revision = rev.revision, rendered_configuration = p_changes
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN QUERY SELECT 'rendered'::text, rev.revision;
END
$$;

-- Fails the environment's starting operation whose render cannot be made, on the worker pool:
-- MANIFEST_RENDER_FAILED with p_reason, through the terminal transition. p_changes are the
-- changes the failed render carried, as delivery_render_input gave them. Outcomes are the
-- terminal transition's; changed when a change moved into or out of the operation since, so
-- the failure may be of a value no longer wanted and the worker renders again; or
-- not_starting when the operation is not the one starting.
CREATE FUNCTION delivery_fail_render(p_environment_uid UUID, p_operation_id UUID, p_changes JSONB, p_reason TEXT)
RETURNS TABLE (outcome TEXT, event_id BIGINT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_render');
    IF num_nulls(p_environment_uid, p_operation_id, p_changes, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_render takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND OR op.state <> 'starting' OR env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'not_starting'::text, NULL::bigint;
        RETURN;
    END IF;
    IF public.delivery_render_changes(p_environment_uid, p_operation_id) IS DISTINCT FROM p_changes THEN
        RETURN QUERY SELECT 'changed'::text, NULL::bigint;
        RETURN;
    END IF;
    RETURN QUERY SELECT f.outcome, f.event_id
    FROM public.delivery_finish_operation(env.tenant_id, p_environment_uid, p_operation_id, NULL, 'failed',
        'MANIFEST_RENDER_FAILED', p_reason, NULL) AS f;
END
$$;

-- The environment's configuration version, for a caller that renders a deploy, rollback or
-- promote before it asks for it: the request carries the version the snapshot was rendered
-- with, and the snapshot is used only while the environment is still at it. Under the
-- tenant's scope, for a live environment of the tenant.
CREATE FUNCTION delivery_configuration_version(p_tenant_id TEXT, p_environment_uid UUID)
RETURNS BIGINT
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    v BIGINT;
BEGIN
    IF p_tenant_id IS DISTINCT FROM current_setting('app.tenant_id', true) THEN
        RAISE EXCEPTION 'tenant % is not the tenant in scope', p_tenant_id USING ERRCODE = 'LD006';
    END IF;
    SELECT e.configuration_version INTO v FROM public.delivery_environments e
    WHERE e.environment_uid = p_environment_uid AND e.tenant_id = p_tenant_id AND e.deleted_at IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    RETURN v;
END
$$;

REVOKE ALL ON FUNCTION delivery_is_configuration_kind(TEXT),
    delivery_desired_changes(UUID), delivery_set_changes(UUID, UUID), delivery_render_changes(UUID, UUID),
    delivery_served_release(UUID),
    delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID, TEXT),
    delivery_supersede_kind_in_set(TEXT, UUID, UUID, TEXT, UUID),
    delivery_start_operation(UUID, UUID),
    delivery_finish_operation(TEXT, UUID, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT),
    delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT, JSONB, BIGINT),
    delivery_render_input(UUID), delivery_render_operation(UUID, UUID, JSONB, BYTEA),
    delivery_fail_render(UUID, UUID, JSONB, TEXT), delivery_configuration_version(TEXT, UUID)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT, JSONB, BIGINT)
    TO loop_runtime_worker;
GRANT EXECUTE ON FUNCTION delivery_render_input(UUID), delivery_render_operation(UUID, UUID, JSONB, BYTEA),
    delivery_fail_render(UUID, UUID, JSONB, TEXT) TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT, JSONB, BIGINT) TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_configuration_version(TEXT, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
