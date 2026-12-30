-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors
-- replaces function workflow_clock_slot from workflow_run_outputs
-- replaces function workflow_results_probe from workflow_run_outputs

-- The output deadline's clock (RunDeadline.tla) is read in one place, workflow_clock, and
-- both of its readers go through it: workflow_clock_slot, which numbers the slots of the
-- arrivals, the start and the evaluation, and workflow_results_probe, which records when the
-- results service answered. It is the database's clock_timestamp(), as before. A test that
-- drives the deadline slot by slot replaces workflow_clock with a time it sets and advances
-- itself, so the slot its work falls in does not depend on how loaded its host is (#1961).
BEGIN;

CREATE FUNCTION workflow_clock()
RETURNS TIMESTAMPTZ
LANGUAGE sql VOLATILE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT clock_timestamp()
$$;

CREATE OR REPLACE FUNCTION workflow_clock_slot(p_slot_ms INTEGER)
RETURNS BIGINT
LANGUAGE sql VOLATILE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT floor(extract(epoch FROM public.workflow_clock()) * 1000 / p_slot_ms)::BIGINT
$$;

CREATE OR REPLACE FUNCTION workflow_results_probe()
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_results_probe');
    INSERT INTO public.workflow_results_probes (probed_at) VALUES (public.workflow_clock()) ON CONFLICT DO NOTHING;
    DELETE FROM public.workflow_results_probes p WHERE p.probed_at < public.workflow_clock() - interval '1 day';
END
$$;

REVOKE ALL ON FUNCTION workflow_clock() FROM PUBLIC;

COMMIT;
