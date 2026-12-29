-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- How the operation of a cell's candidate ended, for the cell (#1625;
-- formal/delivery/ApplyDesign.tla Requery).
--
-- The API ends each delivery operation (delivery_finish_operation, 000106) and nothing told
-- the cell: it kept its candidate and could not tell an activated revision from a failed one.
-- delivery_candidate_outcomes answers, for each environment and the epoch and revision the
-- cell holds as its candidate, how the operation of that revision stands:
--   none        the revision is not one the API delivered to this cell, or it was recorded
--               without an operation, settled, and is still the environment's latest; the
--               cell learns nothing from it
--   in_flight   the operation, or the settlement of a revision recorded without one, has
--               not ended: the cell keeps its candidate and asks again
--   succeeded   the operation activated the revision: the cell confirms it
--   failed, cancelled, superseded
--               the operation ended without activating it, or the revision was recorded
--               without one and a later revision followed it: the cell gives it up
-- A revision the API delivered to this cell under another epoch than the one named is
-- superseded: what the cell holds is not that revision.
--
-- Only the terminal decides: the environment's ACTIVE pointer says which revision succeeded
-- last, and a revision that is not ACTIVE may still be in flight. active_revision is
-- returned beside the outcome, 0 while the environment has none, and decides nothing.
--
-- It reads committed rows only and writes nothing, so it runs in a transaction of its own
-- for the worker (000098). An environment of another cell, or a revision of another cell, is
-- answered none with active_revision 0: a cell learns nothing of what is not its own.
--
-- Errors as in 000092: LD006 for a NULL argument, arrays of different lengths, more than
-- 1000 environments, or a negative epoch or revision.

BEGIN;

CREATE FUNCTION delivery_candidate_outcomes(p_cell_id TEXT, p_environment_uids UUID[],
    p_placement_epochs BIGINT[], p_revisions BIGINT[])
RETURNS TABLE (outcome TEXT, active_revision BIGINT)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_candidate_outcomes');
    IF num_nulls(p_cell_id, p_environment_uids, p_placement_epochs, p_revisions) > 0
       OR array_position(p_environment_uids, NULL) IS NOT NULL
       OR array_position(p_placement_epochs, NULL) IS NOT NULL
       OR array_position(p_revisions, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_placement_epochs) <> cardinality(p_environment_uids)
       OR cardinality(p_revisions) <> cardinality(p_environment_uids) THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: % environments, % epochs and % revisions',
            cardinality(p_environment_uids), cardinality(p_placement_epochs), cardinality(p_revisions)
            USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_environment_uids) > 1000 THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: % environments, above 1000', cardinality(p_environment_uids)
            USING ERRCODE = 'LD006';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_placement_epochs, p_revisions) AS c(epoch, revision)
               WHERE c.epoch < 0 OR c.revision < 0) THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: an epoch or a revision below 0' USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    SELECT CASE
               WHEN r.environment_uid IS NULL THEN 'none'
               WHEN r.placement_epoch <> u.epoch THEN 'superseded'
               -- A revision recorded without an operation (000092) ends by its settlement,
               -- which activates nothing: in flight until then, superseded once a later
               -- revision of the environment is recorded, and none in between.
               WHEN o.environment_uid IS NULL AND e.inflight_operation_id = r.operation_id THEN 'in_flight'
               WHEN o.environment_uid IS NULL AND EXISTS (
                   SELECT 1 FROM public.delivery_revisions later
                   WHERE later.environment_uid = r.environment_uid AND later.revision > r.revision) THEN 'superseded'
               WHEN o.environment_uid IS NULL THEN 'none'
               ELSE o.state
           END::text,
           CASE WHEN r.environment_uid IS NULL THEN 0 ELSE COALESCE(e.active_revision, 0) END::bigint
    FROM unnest(p_environment_uids, p_placement_epochs, p_revisions) WITH ORDINALITY AS u(environment_uid, epoch, revision, n)
    LEFT JOIN public.delivery_revisions r
      ON r.environment_uid = u.environment_uid AND r.revision = u.revision AND r.cell_id = p_cell_id
    LEFT JOIN public.delivery_operations o
      ON o.environment_uid = r.environment_uid AND o.operation_id = r.operation_id
    LEFT JOIN public.delivery_environments e
      ON e.environment_uid = r.environment_uid
    ORDER BY u.n;
END
$$;

REVOKE ALL ON FUNCTION delivery_candidate_outcomes(TEXT, UUID[], BIGINT[], BIGINT[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_candidate_outcomes(TEXT, UUID[], BIGINT[], BIGINT[]) TO loop_runtime_worker;

COMMIT;
