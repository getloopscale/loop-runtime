-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back: both readers of the deadline's clock read clock_timestamp()
-- again, as 000111 made them.
BEGIN;

CREATE OR REPLACE FUNCTION workflow_results_probe()
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_results_probe');
    INSERT INTO public.workflow_results_probes (probed_at) VALUES (clock_timestamp()) ON CONFLICT DO NOTHING;
    DELETE FROM public.workflow_results_probes p WHERE p.probed_at < clock_timestamp() - interval '1 day';
END
$$;

CREATE OR REPLACE FUNCTION workflow_clock_slot(p_slot_ms INTEGER)
RETURNS BIGINT
LANGUAGE sql VOLATILE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT floor(extract(epoch FROM clock_timestamp()) * 1000 / p_slot_ms)::BIGINT
$$;

DROP FUNCTION workflow_clock();

COMMIT;
