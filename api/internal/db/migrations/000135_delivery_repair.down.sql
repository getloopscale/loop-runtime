-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Back to one command per key: the redelivered commands go. A redelivery still pending
-- goes with them, so its cell gets the revision again only from the next one.

BEGIN;

DROP FUNCTION delivery_repair_environment(UUID);
DROP FUNCTION delivery_repair_candidates(UUID, INTEGER);
ALTER TABLE delivery_cell_states
    DROP CONSTRAINT delivery_cell_states_repaired_whole,
    DROP COLUMN repaired_unobservable_session,
    DROP COLUMN repaired_unobservable_seq;

-- The guard of 000103.
CREATE OR REPLACE FUNCTION delivery_commands_guard() RETURNS trigger
LANGUAGE plpgsql
AS $$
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

-- The table forces row-level security; the restore policy (000104) lets the owner see
-- every row while loop_runtime.delivery_restore is on.
SET LOCAL loop_runtime.delivery_restore = 'on';
DELETE FROM delivery_commands WHERE redelivery > 0;
SET LOCAL loop_runtime.delivery_restore = 'off';
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_key;
ALTER TABLE delivery_commands
    ADD CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind);
ALTER TABLE delivery_commands DROP COLUMN redelivery;

COMMIT;
