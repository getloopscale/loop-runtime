-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION workflow_run_tick_output_deadline(UUID, BIGINT);
DROP FUNCTION workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT);
DROP FUNCTION workflow_run_grant_upload(UUID, TEXT, TEXT);
DROP FUNCTION workflow_run_cell_report(TEXT, UUID, TEXT, TEXT, TEXT, BOOLEAN, TEXT[], TEXT[], BOOLEAN);
DROP FUNCTION workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT);
DROP FUNCTION workflow_run_resolve(TEXT, UUID);
DROP FUNCTION workflow_run_cancel(TEXT, UUID);
DROP FUNCTION workflow_retry(TEXT, UUID, UUID, TEXT, BIGINT, BIGINT, INTEGER);
DROP FUNCTION workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BYTEA[], INTEGER, INTEGER, BIGINT, BIGINT, INTEGER);
DROP FUNCTION workflow_run_lock(UUID, TEXT);
DROP FUNCTION workflow_run_decide(UUID);
DROP FUNCTION workflow_release_if_settled(UUID);
DROP FUNCTION workflow_run_event(public.workflow_runs, TEXT);

-- The owner reaches no tenant's events of its own (000064): a policy that lives only in
-- this transaction lets it remove the run events of every tenant.
CREATE POLICY platform_events_workflow_run_removal ON platform_events TO CURRENT_USER
    USING (idempotency_key LIKE 'run/%' AND event_type LIKE 'run.%');
DELETE FROM platform_events WHERE idempotency_key LIKE 'run/%' AND event_type LIKE 'run.%';
DROP POLICY platform_events_workflow_run_removal ON platform_events;
DROP POLICY platform_events_workflow_run_functions ON platform_events;

ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_winner_output, DROP CONSTRAINT workflow_runs_input_output;
DROP TABLE workflow_run_outputs;
DROP TABLE workflow_run_pods;
DROP TABLE workflow_runs;
DROP TABLE workflow_stages;
DROP TABLE workflows;
DROP FUNCTION workflow_immutable_guard();
DROP FUNCTION workflow_runs_guard();

COMMIT;
