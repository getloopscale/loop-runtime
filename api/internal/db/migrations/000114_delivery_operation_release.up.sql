-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_record_operation_end from delivery_pending_operations

-- The release of a delivery deploy follows its operation (#1649).
--
-- A deploy through the outbox records its release READY. Nothing else moves it: the GitOps
-- activation never sees it, and the reaper leaves it alone (StaleReleaseRows, by the index
-- below). So the end of the operation moves it, in the transaction that ends the operation,
-- through delivery_record_operation_end, which every end of an operation goes through (a
-- decision, a failure, a cancellation, a newer request that supersedes a pending one). The release and the operation's terminal
-- state then commit together, and no path that ends an operation can leave its release
-- behind.
--
-- A deploy names a release that exists, of its environment: LD037 when it does not exist,
-- LD036 when it is of another environment, when the deploy's transaction commits and when
-- the operation ends.

BEGIN;

-- The status of the release a deploy names, after the checks that it exists (LD037) and is
-- of the deploy's environment (LD036). Run under the tenant's scope, which releases need for
-- the schema's owner. Takes no row type, so no table of an earlier migration depends on it.
-- Not executable by any role.
CREATE FUNCTION delivery_release_of(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_release_id TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env public.delivery_environments;
    rel public.releases;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO rel FROM public.releases r WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'deploy % of environment % names release %, which tenant % does not have', p_operation_id,
            p_environment_uid, p_release_id, p_tenant_id USING ERRCODE = 'LD037';
    END IF;
    IF (rel.project_id, rel.environment) IS DISTINCT FROM (env.project_id, env.environment) THEN
        RAISE EXCEPTION 'deploy % of environment %/% names release % of %/%', p_operation_id,
            env.project_id, env.environment, rel.id, rel.project_id, rel.environment USING ERRCODE = 'LD036';
    END IF;
    RETURN rel.status;
END
$$;

-- A deploy names a release of its environment that exists, checked when its transaction
-- commits: the deploy asks for its operation before it records the release, because the
-- worker's role runs an outbox function only as the first write of its transaction (LD007).
-- Not a foreign key: delivery rows outlive a tenant's deletion (000092), its releases do not.
CREATE FUNCTION delivery_operations_name_a_release() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    prev TEXT;
BEGIN
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', NEW.tenant_id, true);
    PERFORM public.delivery_release_of(NEW.tenant_id, NEW.environment_uid, NEW.operation_id, NEW.release_id);
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    RETURN NULL;
END
$$;

CREATE CONSTRAINT TRIGGER delivery_operations_name_a_release
    AFTER INSERT ON delivery_operations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.operation_kind = 'deploy')
    EXECUTE FUNCTION delivery_operations_name_a_release();

-- Moves the release of a deploy that ended, under the tenant's scope its caller set, along
-- the release lifecycle (pkg/statemachine/release.go):
--   succeeded             READY -> PENDING -> ACTIVE, after the environment's ACTIVE release,
--                         if another, goes ACTIVE -> SUPERSEDED (at most one is ACTIVE);
--   failed                READY -> PENDING -> SYNC_FAILED;
--   cancelled, superseded READY -> PENDING -> CANCELLED: nothing of it runs in a cell.
-- A release already past PENDING (a project deleted cancels its releases) keeps its state:
-- the lifecycle has no way back. Raises what delivery_release_of raises. Not executable by
-- any role.
CREATE FUNCTION delivery_end_release(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_release_id TEXT, p_transition TEXT)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env        public.delivery_environments;
    rel_status TEXT;
    rel        public.releases;
BEGIN
    -- The releases this end may change, its own and the environment's ACTIVE one, are locked
    -- in id order before any is read. The project-delete cascade locks all of the
    -- environment's releases in that order (LockReleaseStatusesByEnv), so the two cannot
    -- deadlock, and neither acts on a status the other is changing: this path does not take
    -- the environment lock. No other release is locked: a rollback and the GitOps activation
    -- lock theirs in an order of their own, and an end that held one of them could close a
    -- cycle.
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.id = p_release_id OR r.status = 'ACTIVE')
    ORDER BY r.id
    FOR UPDATE;
    rel_status := public.delivery_release_of(p_tenant_id, p_environment_uid, p_operation_id, p_release_id);
    IF rel_status NOT IN ('READY', 'PENDING') THEN
        RETURN;
    END IF;
    SELECT * INTO rel FROM public.releases r WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id;
    IF rel_status = 'READY' THEN
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'READY', 'PENDING');
    END IF;
    IF p_transition = 'succeeded' THEN
        UPDATE public.releases r SET status = 'SUPERSEDED'
        WHERE r.tenant_id = rel.tenant_id AND r.project_id = rel.project_id
          AND r.environment = rel.environment AND r.status = 'ACTIVE' AND r.id <> rel.id;
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'ACTIVE');
    ELSIF p_transition = 'failed' THEN
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'SYNC_FAILED');
    ELSE
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'CANCELLED');
    END IF;
END
$$;

-- One step of the release lifecycle, from the state the caller read under the row's lock.
CREATE FUNCTION delivery_step_release(p_release_id TEXT, p_tenant_id TEXT, p_from TEXT, p_to TEXT)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    UPDATE public.releases r SET status = p_to
    WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id AND r.status = p_from;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'release % of tenant % is not %, so it does not go to %', p_release_id, p_tenant_id,
            p_from, p_to;
    END IF;
END
$$;

CREATE OR REPLACE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_superseded_by UUID)
RETURNS BIGINT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env  public.delivery_environments;
    op   public.delivery_operations;
    src  public.delivery_environments;
    k    TEXT;
    ev   BIGINT;
    prev TEXT;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    k := 'delivery/' || op.environment_uid::text || '/' || op.operation_id::text || '/' || p_transition;

    IF op.source_environment_uid IS NOT NULL THEN
        SELECT * INTO src FROM public.delivery_environments s WHERE s.environment_uid = op.source_environment_uid;
    END IF;
    -- platform_events is scoped by app.tenant_id for the schema's owner; the tenant's scope is
    -- set for the insert alone and the caller's is put back.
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
            'revision', op.revision,
            'release_id', op.release_id,
            'source_environment', src.environment,
            'superseded_by', p_superseded_by,
            'status', CASE p_transition WHEN 'succeeded' THEN 'success' ELSE p_transition END,
            'reason_code', NULLIF(p_reason_code, ''),
            'reason', NULLIF(p_reason, ''),
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))),
        'loop-runtime-api')
    RETURNING id INTO ev;
    -- releases is scoped the same way: the release moves under the tenant's scope too.
    IF op.operation_kind = 'deploy' THEN
        PERFORM public.delivery_end_release(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition);
    END IF;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp(),
        pending_snapshot = NULL, superseded_by = p_superseded_by
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN ev;
END
$$;

REVOKE ALL ON FUNCTION delivery_release_of(TEXT, UUID, UUID, TEXT),
    delivery_operations_name_a_release(),
    delivery_end_release(TEXT, UUID, UUID, TEXT, TEXT),
    delivery_step_release(TEXT, TEXT, TEXT, TEXT),
    delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID)
    FROM PUBLIC;

-- The release reaper asks, for each stale release, whether a delivery deploy names it.
CREATE INDEX delivery_operations_deploy_release ON delivery_operations (tenant_id, release_id)
    WHERE operation_kind = 'deploy';

COMMIT;
