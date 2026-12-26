-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes back 000120: the claim returns the columns 000098 gave it, without the restore
-- generation.

BEGIN;

DROP FUNCTION delivery_claim_commands(TEXT, FLOAT8, INTEGER);

CREATE FUNCTION delivery_claim_commands(p_cell_id TEXT, p_lease_seconds FLOAT8, p_batch INTEGER)
RETURNS TABLE (id UUID, tenant_id TEXT, environment_uid UUID, cell_id TEXT, placement_epoch BIGINT,
    revision BIGINT, kind TEXT, snapshot_digest TEXT, claim_id UUID, claim_expires_at TIMESTAMPTZ,
    attempts INTEGER, operation_id UUID, operation_kind TEXT, snapshot BYTEA)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_claim_commands');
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

REVOKE ALL ON FUNCTION delivery_claim_commands(TEXT, FLOAT8, INTEGER) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_claim_commands(TEXT, FLOAT8, INTEGER) TO loop_runtime_worker;

COMMIT;
