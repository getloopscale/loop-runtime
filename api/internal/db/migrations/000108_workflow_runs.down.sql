-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP POLICY IF EXISTS platform_events_workflow_run_functions ON platform_events;
DROP TABLE workflow_results_probes;
DROP TABLE workflow_run_reports_used;
DROP TABLE workflow_run_report_arrivals;
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_winner_output, DROP CONSTRAINT workflow_runs_input_output;
DROP TABLE workflow_run_outputs;
DROP TABLE workflow_run_intents;
DROP TABLE workflow_run_pods;
DROP TABLE workflow_runs;
DROP TABLE workflow_stages;
DROP TABLE workflows;
DROP FUNCTION workflow_immutable_guard();
DROP FUNCTION workflow_runs_guard();

COMMIT;
