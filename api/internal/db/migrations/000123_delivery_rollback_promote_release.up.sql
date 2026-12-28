-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The releases of a delivery rollback and of a delivery promote follow their operation, as
-- the release of a deploy does since 000114.
--
-- A promote records the release it delivers in its target environment, READY, as a deploy
-- does: its end moves that release the way a deploy's end moves its own
-- (delivery_end_release), and the release reaper leaves it alone.
--
-- A rollback records no release. It names the release it brings back, one that was ACTIVE
-- and is SUPERSEDED, and its revision carries that release's render with the environment's
-- configuration of now (#625). Its end, in the transaction that ends the operation:
--   succeeded                        the environment's ACTIVE release goes ACTIVE ->
--                                    SUPERSEDED, and the target SUPERSEDED -> ACTIVE;
--   failed, cancelled, superseded    no release moves: the release that was ACTIVE stays
--                                    ACTIVE, and the target stays SUPERSEDED, a target again.
-- A target that is no longer SUPERSEDED when the rollback succeeds (a deleted project
-- cancelled it) keeps its state, and so does the ACTIVE release. The record of the rollback
-- (rollbacks, by its operation_id) closes in the same transaction: SUCCEEDED when the target
-- is ACTIVE, FAILED otherwise, with the reason.
--
-- Every operation that names a release names one of its environment that exists: LD037 and
-- LD036 of delivery_release_of, when its transaction commits (000122's trigger) and when it
-- ends.
--
-- The end of an operation is 000122's, with the configuration operations: this migration
-- changes only which kinds move a release there.

BEGIN;

-- The release reaper asks, for each stale release, whether a delivery deploy or promote names
-- it (StaleReleaseRows). A rollback's target is SUPERSEDED, never stale.
DROP INDEX delivery_operations_deploy_release;
CREATE INDEX delivery_operations_deploy_release ON delivery_operations (tenant_id, release_id)
    WHERE operation_kind IN ('deploy', 'promote');

-- The record of a rollback through the outbox names its operation, which closes it.
ALTER TABLE rollbacks ADD COLUMN operation_id UUID;
CREATE UNIQUE INDEX rollbacks_operation_id ON rollbacks (operation_id) WHERE operation_id IS NOT NULL;

-- Moves the releases of a rollback that ended and closes its record, under the tenant's scope
-- its caller set. Raises what delivery_release_of raises. Not executable by any role.
CREATE FUNCTION delivery_end_rollback(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_release_id TEXT, p_transition TEXT, p_reason_code TEXT, p_reason TEXT)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env        public.delivery_environments;
    rel_status TEXT;
    failure    TEXT;
BEGIN
    -- The releases this end may change, the target and the environment's ACTIVE one, are
    -- locked in id order before any is read, as delivery_end_release locks a deploy's.
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.id = p_release_id OR r.status = 'ACTIVE')
    ORDER BY r.id
    FOR UPDATE;
    rel_status := public.delivery_release_of(p_tenant_id, p_environment_uid, p_operation_id, p_release_id);
    IF p_transition = 'succeeded' AND rel_status = 'SUPERSEDED' THEN
        UPDATE public.releases r SET status = 'SUPERSEDED'
        WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id
          AND r.environment = env.environment AND r.status = 'ACTIVE' AND r.id <> p_release_id;
        PERFORM public.delivery_step_release(p_release_id, p_tenant_id, 'SUPERSEDED', 'ACTIVE');
        rel_status := 'ACTIVE';
    END IF;
    IF p_transition = 'succeeded' AND rel_status = 'ACTIVE' THEN
        failure := '';
    ELSIF p_transition = 'succeeded' THEN
        failure := format('the target release %s is %s and was not made active', p_release_id, rel_status);
    ELSE
        failure := COALESCE(NULLIF(p_reason, ''), NULLIF(p_reason_code, ''), 'the rollback ended ' || p_transition);
    END IF;
    UPDATE public.rollbacks b
    SET status = CASE WHEN failure = '' THEN 'SUCCEEDED' ELSE 'FAILED' END,
        failure_reason = failure, finished_at = clock_timestamp()
    WHERE b.tenant_id = p_tenant_id AND b.operation_id = p_operation_id AND b.status = 'IN_PROGRESS';
END
$$;

-- replaces function delivery_record_operation_end from delivery_configuration_operations
CREATE OR REPLACE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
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
    IF op.operation_kind IN ('deploy', 'promote') THEN
        PERFORM public.delivery_end_release(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition);
    ELSIF op.operation_kind = 'rollback' THEN
        PERFORM public.delivery_end_rollback(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition, p_reason_code, p_reason);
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

REVOKE ALL ON FUNCTION delivery_end_rollback(TEXT, UUID, UUID, TEXT, TEXT, TEXT, TEXT),
    delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID, TEXT)
    FROM PUBLIC;

-- A rollback through the outbox ends here, in the transaction that ends its operation, where
-- no Go code counts it in loop_runtime_rollbacks_total (a GitOps rollback is counted by the
-- rollback orchestrator, and its record names no operation). The rollback counter of the
-- background loops claims each closed record once, setting counted_at, and counts what the
-- claim returns. SKIP LOCKED keeps two claims at once from returning the same record, and a
-- claim that waited on a record another claim then committed reads its counted_at again.
-- A counter that dies between its commit and its count loses that count; none is counted twice.
ALTER TABLE rollbacks ADD COLUMN counted_at TIMESTAMPTZ;
CREATE INDEX rollbacks_to_count ON rollbacks (finished_at, id)
    WHERE operation_id IS NOT NULL AND counted_at IS NULL AND status <> 'IN_PROGRESS';

-- The claim runs as the schema's owner, across tenants, only for the worker's session.
CREATE POLICY rollbacks_worker_functions ON rollbacks TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- The decision that activates a rollback points the environment target at its target, with
-- who asked for the rollback (DeliveredRollbackRelease): the worker reads the record across
-- tenants, as it reads releases.
CREATE POLICY rollbacks_worker_cross_tenant ON rollbacks FOR SELECT TO loop_runtime_worker USING (true);

CREATE FUNCTION delivery_claim_ended_rollbacks(p_batch INT)
RETURNS TABLE (tenant_id TEXT, environment TEXT, status TEXT)
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    UPDATE public.rollbacks b SET counted_at = clock_timestamp()
    WHERE b.id IN (
        SELECT r.id FROM public.rollbacks r
        WHERE r.operation_id IS NOT NULL AND r.counted_at IS NULL AND r.status <> 'IN_PROGRESS'
        ORDER BY r.finished_at, r.id
        LIMIT p_batch
        FOR UPDATE SKIP LOCKED)
    RETURNING b.tenant_id, b.environment, b.status;
$$;

REVOKE ALL ON FUNCTION delivery_claim_ended_rollbacks(INT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_claim_ended_rollbacks(INT) TO loop_runtime_worker;

COMMIT;
