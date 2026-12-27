-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- When each cell's delivery agent last claimed, so a cell whose agent stopped asking is seen
-- (#1395). A claim that finds nothing due still records its time: an idle cell and a silent
-- one only differ here. The serving roles read the table; only delivery_claim_commands
-- writes a time, and only the trigger on cells adds a row.
--
-- The row is per cell, not per tenant, and holds no tenant data, so it carries no row
-- security, as the cells table carries none.
--
-- Every registered cell has its row from the start, with no time until its first claim, so
-- a claim only ever updates. It takes the row with SKIP LOCKED, as it takes the commands: two
-- dispatchers of one cell never wait for each other (the outbox's rule since 000092). A
-- claim that finds the row held leaves the time to the claim holding it, which records the
-- same moment within the length of one claim, and the time never moves back. When the claim
-- holding the row rolls back, the one that skipped it is not recorded, and the cell's time
-- is one claim late until its next claim, a round of its agent later; a cell's time is
-- read against a 5 minute bound, many rounds long.
--
-- The claim function keeps its signature, owner, grants and body, with the update added at
-- the end.

BEGIN;

CREATE TABLE delivery_cell_claims (
    cell_id TEXT PRIMARY KEY REFERENCES cells (cell_id) ON UPDATE CASCADE ON DELETE CASCADE,
    -- NULL until the cell's agent first claims.
    last_claim_at TIMESTAMPTZ
);

INSERT INTO delivery_cell_claims (cell_id) SELECT cell_id FROM cells;

CREATE FUNCTION delivery_cell_claims_register()
RETURNS TRIGGER
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    INSERT INTO public.delivery_cell_claims (cell_id) VALUES (NEW.cell_id) ON CONFLICT DO NOTHING;
    RETURN NULL;
END
$$;

CREATE TRIGGER delivery_cell_claims_register AFTER INSERT ON cells
    FOR EACH ROW EXECUTE FUNCTION delivery_cell_claims_register();

CREATE OR REPLACE FUNCTION delivery_claim_commands(p_cell_id TEXT, p_lease_seconds FLOAT8, p_batch INTEGER)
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
    UPDATE public.delivery_cell_claims k
    SET last_claim_at = GREATEST(k.last_claim_at, clock_timestamp())
    WHERE k.cell_id = ANY(ARRAY(
        SELECT x.cell_id FROM public.delivery_cell_claims x
        WHERE x.cell_id = p_cell_id
        FOR NO KEY UPDATE SKIP LOCKED
    ));
END
$$;

REVOKE ALL ON delivery_cell_claims FROM PUBLIC;
REVOKE ALL ON FUNCTION delivery_cell_claims_register() FROM PUBLIC;
REVOKE ALL ON delivery_cell_claims FROM loop_runtime_worker;
GRANT SELECT ON delivery_cell_claims TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_claims FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_claims FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_cell_claims TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
