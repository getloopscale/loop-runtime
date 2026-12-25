-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes 000106 back. It refuses (55000) while any operation is recorded or any environment
-- has an ACTIVE revision: the schema before it has no place for either, and dropping them
-- would forget which revision serves.

BEGIN;

-- The environments' table first, as the runtime and the up migration lock it.
LOCK TABLE delivery_environments IN ACCESS EXCLUSIVE MODE;
LOCK TABLE delivery_operations IN ACCESS EXCLUSIVE MODE;

-- The forced row security is set aside for the check, as only the owner can: without a
-- tenant scope the owner would see no row and drop them all.
ALTER TABLE delivery_environments NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_operations NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    -- Under READ COMMITTED only, as 000104's rollback: a snapshot taken before the locks
    -- would miss an operation committed while they were awaited.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'the rollback of 000106 runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM delivery_operations) OR EXISTS (SELECT 1 FROM delivery_environments WHERE active_revision IS NOT NULL) THEN
        RAISE EXCEPTION 'delivery operations are recorded: 000106 cannot be taken back without losing them'
            USING ERRCODE = '55000';
    END IF;
END
$$;
ALTER TABLE delivery_environments FORCE ROW LEVEL SECURITY;

-- 000104's settlement, which knows no operations.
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

DROP FUNCTION delivery_finish_operation(TEXT, UUID, UUID, BIGINT, TEXT, TEXT, TEXT);
DROP FUNCTION delivery_terminal_event_type(TEXT, TEXT);
DROP FUNCTION delivery_begin_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT);
DROP TRIGGER delivery_environments_active_guard ON delivery_environments;
DROP FUNCTION delivery_environments_active_guard();
DROP TABLE delivery_operations;
DROP FUNCTION delivery_operations_guard();
DROP FUNCTION delivery_reason_code_fits(TEXT, TEXT);
ALTER TABLE delivery_environments DROP CONSTRAINT delivery_environments_active_revision;
ALTER TABLE delivery_environments DROP COLUMN active_revision;
ALTER TABLE delivery_revisions DROP CONSTRAINT delivery_revisions_operation_revision;

COMMIT;
