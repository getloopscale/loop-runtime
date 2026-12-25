// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// sqlEdit replaces the only copy of From in File, a migration, with To.
type sqlEdit struct{ File, From, To string }

// mutant takes guards out with Edits; Test must then fail. A test that fails on a constraint
// or trigger the mutant left (SQLSTATE class 23) caught a second layer, not the guard, unless
// ByConstraint says that refusal is the failure the guard prevents.
type mutant struct {
	Name         string
	Test         string
	Edits        []sqlEdit
	ByConstraint bool
}

// workflowRunMutants each take one guard of the workflow run migrations out, and name the
// test (workflow_runs_test.go, workflow_run_reports_test.go) that must then fail. A joint mutant takes out every copy of a
// guard the schema holds twice, such as a check and the constraint behind it.
var workflowRunMutants = []mutant{
	{"success-needs-bound", "TestSuccessNeedsTheBoundJob", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`,
			"      AND p.state IN"},
	}, false},
	{"success-needs-pod", "TestTwoStageWorkflowPassesTheConfirmedOutput", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"IF first_output IS NOT NULL AND first_succeeded THEN",
			"IF first_output IS NOT NULL THEN"},
	}, false},
	{"success-needs-intact", "TestSuccessNeedsIntactOutputOfASucceededProducerAndAComplete", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`    WHERE o.run_id = run.run_id AND o.intact
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`,
			`    WHERE o.run_id = run.run_id
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`},
	}, false},
	{"success-needs-complete", "TestAnUnknownRunWithAnEligibleOutputWaitsForComplete", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') THEN"},
	}, false},
	{"success-first-recorded", "TestFirstRecordedOutputWins", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`      AND p.state IN ('admitted', 'succeeded')
    ORDER BY o.record_seq`,
			`      AND p.state = 'succeeded'
    ORDER BY o.record_seq`},
	}, false},
	{"cancel-blocks-success-joint", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN",
			"    IF run.state IN ('AwaitingOutput', 'Unknown', 'Cancelling') AND run.job_condition = 'complete' THEN"},
		{"000103_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Succeeded')) THEN"},
	}, false},
	{"cancel-blocks-job-fail-joint", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"    IF run.state IN ('Running', 'Unknown') AND run.job_condition = 'failed' THEN",
			"    IF run.state IN ('Running', 'Unknown', 'Cancelling') AND run.job_condition = 'failed' THEN"},
		{"000103_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Failed')) THEN"},
	}, false},
	{"cancel-blocks-grant", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    IF run.state NOT IN ('Running', 'AwaitingOutput')",
			"    IF run.state NOT IN ('Running', 'AwaitingOutput', 'Cancelling')"},
	}, false},
	{"grant-needs-admitted", "TestGateAdmitsOnlyTheBoundJob", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"                        AND p.state = 'admitted') THEN",
			"                        ) THEN"},
	}, false},
	{"cancel-needs-no-job", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`    SELECT run.cell_acked_generation = 2 AND run.name_empty
`,
			`    SELECT run.cell_acked_generation = 2
`},
	}, false},
	{"cancel-needs-outcomes", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = run.run_id AND p.state = 'admitted')
$$;`,
			`
$$;`},
	}, false},
	{"cancel-needs-stop-joint", "TestReportAheadOfItsAcknowledgementLeavesNoState", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"    SELECT run.cell_acked_generation = 2 AND run.name_empty",
			"    SELECT run.name_empty"},
		{"000105_workflow_run_cell.up.sql",
			`    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;`,
			`    IF false THEN
        RETURN 'ahead';
    END IF;`},
		{"000103_workflow_runs.up.sql",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (NOT name_empty OR cell_acked_generation = 2),",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (true),"},
		{"000103_workflow_runs.up.sql",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0 CHECK (reported_generation BETWEEN 0 AND cell_acked_generation),",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0,"},
	}, false},
	{"start-gate-checks-job", "TestGateAdmitsOnlyTheBoundJob", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"    ELSIF NOT (run.state = 'Running' AND run.job_uid = p_job_uid) THEN",
			"    ELSIF NOT (run.state = 'Running') THEN"},
	}, false},
	{"resolve-cond", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN",
			"       THEN"},
	}, false},
	{"resolve-cond-without-job", "TestAPendingRunWhoseWorkflowRunIsGoneCanBeResolved", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN",
			"       OR (run.job_condition = 'none' AND NOT run.condition_lost) THEN"},
	}, false},
	{"resolve-outcomes", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`    IF run.state <> 'Unknown'
       OR EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted')`,
			"    IF run.state <> 'Unknown'"},
	}, false},
	{"resolve-intents", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`       OR EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       OR (run.job_condition = 'complete'`,
			"       OR (run.job_condition = 'complete'"},
	}, false},
	{"deadline-intents", "TestOutputDeadlineWaitsForIntentsAndKeepsLostEvidenceUnknown", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
`,
			`
`},
	}, false},
	{"deadline-pods-joint", "TestOutputDeadlineWaitsForIntentsAndKeepsLostEvidenceUnknown", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"                   WHERE i.run_id = p_run_id AND p.state = 'lost') THEN",
			"                   WHERE false) THEN"},
		{"000107_workflow_run_decisions.up.sql",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed', 'lost')) THEN"},
	}, false},
	{"deadline-pods-admitted-joint", "TestOutputDeadlineWaitsForTheOutcomeOfAProducer", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"                       WHERE i.run_id = p_run_id AND p.state = 'admitted') THEN",
			"                       WHERE false) THEN"},
		{"000107_workflow_run_decisions.up.sql",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed', 'admitted')) THEN"},
	}, false},
	{"cancel-blocks-deadline-joint", "TestCancellingBlocksTheDeadline", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			"    IF run.state = 'AwaitingOutput' AND run.deadline_expired",
			"    IF run.state IN ('AwaitingOutput', 'Cancelling') AND run.deadline_expired"},
		{"000103_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Failed')) THEN"},
	}, false},
	{"release-needs-outcomes", "TestReleaseWaitsForEveryAdmittedPod", []sqlEdit{
		{"000107_workflow_run_decisions.up.sql",
			`       AND run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted') THEN`,
			`       AND run.cell_acked_generation = 2 AND run.name_empty THEN`},
	}, false},
	{"gone-needs-adopted", "TestAReportMadeBeforeTheJobDoesNotLoseIt", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			`        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid
                                  AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid
                                       OR p_workflow_run_uid IS NULL)),`,
			`        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid),`},
	}, false},
	{"latest-name-decides", "TestAStopReportOfAnEmptyNameGivesWayToANewerOne", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,",
			"        name_empty = r.name_empty OR (p_generation = 2 AND p_job_at_name IS NULL),"},
	}, false},
	{"empty-needs-stop", "TestAReportMadeBeforeTheStopDoesNotEmptyTheName", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,",
			"        name_empty = CASE WHEN run.cell_acked_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,"},
	}, false},
	{"recorded-reads-only-retries", "TestAStartCommittedBetweenTheTwoReadsOfARequestIsAReplay", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component
      AND r.previous_run_id IS NOT NULL;`,
			`    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component;`},
	}, false},
	{"one-report-per-stamp", "TestOutputDeadlineCountsOnlyObservedSlots", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			`      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);`,
			";"},
	}, false},
	{"lost-is-final-joint", "TestAConditionArrivingAfterItsLossIsIgnored", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"r.job_condition = 'none' AND NOT r.condition_lost\n",
			"r.job_condition = 'none'\n"},
		{"000103_workflow_runs.up.sql",
			"CHECK (NOT condition_lost OR (job_gone AND job_condition = 'none')),",
			"CHECK (NOT condition_lost OR job_gone),"},
	}, false},
	{"lost-after-read-ignored", "TestALostConditionAfterTheConditionWasReadIsIgnored", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"            OR (p_condition_lost AND r.job_uid IS NOT NULL AND r.job_condition = 'none'\n",
			"            OR (p_condition_lost AND r.job_uid IS NOT NULL\n"},
	}, true},
	{"retry-locks-environment-first", "TestRetryAndADeliveryOnItsEnvironmentDoNotDeadlock", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`    -- in the delivery functions that lock it and then cancel the runs in it.
    SELECT`,
			`    -- in the delivery functions that lock it and then cancel the runs in it.
    prev := public.workflow_run_lock(p_previous_run_id, NULL);
    SELECT`},
	}, false},
	{"outbox-until-ack", "TestARunStaysDueUntilItsAcknowledgement", []sqlEdit{
		{"000105_workflow_run_cell.up.sql",
			"    RETURN QUERY\n    SELECT r.run_id, r.tenant_id",
			"    RETURN QUERY\n    WITH sent AS (UPDATE public.workflow_runs u SET cell_acked_generation = u.cell_generation\n" +
				"        WHERE u.cell_id = p_cell_id AND u.cell_acked_generation < u.cell_generation RETURNING u.run_id)\n" +
				"    SELECT r.run_id, r.tenant_id"},
	}, false},
	{"collect-reads-under-lock", "TestConcurrentCollectionsOfAnOutputAgree", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			`    -- Read again under the run's lock: a concurrent collection may have marked it since.
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
`,
			""},
	}, true},
	{"seal-waits-deadline", "TestSealAndCollectionKeepWhatCanStillWin", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"          AND (p.state <> 'succeeded' OR public.workflow_run_key_of_no_use(run)))",
			"          )"},
	}, false},
	{"keep-winner", "TestSealAndCollectionKeepWhatCanStillWin", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    IF run.terminal_at IS NULL OR run.winner_output_id IS NOT DISTINCT FROM p_output_id",
			"    IF run.terminal_at IS NULL"},
	}, false},
	{"collect-after-terminal", "TestSealAndCollectionKeepWhatCanStillWin", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    IF run.terminal_at IS NULL OR run.winner_output_id",
			"    IF run.winner_output_id"},
	}, false},
	{"retry-after-release", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL",
			"    IF prev.state NOT IN ('Failed', 'Cancelled')"},
	}, false},
	{"retry-after-terminal-joint", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL",
			"    IF false"},
		{"000103_workflow_runs.up.sql",
			"CREATE UNIQUE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)",
			"CREATE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)"},
	}, false},
	{"placement-epoch", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    IF (env.cell_id, env.placement_epoch) IS DISTINCT FROM (prev.cell_id, prev.placement_epoch) THEN",
			"    IF env.cell_id IS DISTINCT FROM prev.cell_id THEN"},
	}, false},
	{"replay-recheck-joint", "TestConcurrentStartReadsAgainUnderTheLock", []sqlEdit{
		{"000103_workflow_runs.up.sql",
			"    CONSTRAINT workflows_operation UNIQUE (environment_uid, operation_id, component),\n",
			""},
		{"000103_workflow_runs.up.sql",
			"CREATE UNIQUE INDEX uq_workflow_runs_request ON workflow_runs",
			"CREATE INDEX uq_workflow_runs_request ON workflow_runs"},
		{"000104_workflow_run_requests.up.sql",
			`    -- the first read and the lock.
    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);`,
			`    -- the first read and the lock.
    prior := NULL;`},
	}, false},
	{"retry-replay-recheck", "TestRetryReplaysTheSameRequestAndRefusesAnother", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`    -- the first read and the lock.
    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);`,
			`    -- the first read and the lock.
    prior := NULL;`},
	}, false},
	{"retry-digest-checked", "TestRetryReplaysTheSameRequestAndRefusesAnother", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"        IF p_kind <> 'retry' OR run.request_digest IS DISTINCT FROM p_digest",
			"        IF p_kind <> 'retry'"},
	}, false},
	{"identity-component", "TestStartIdentityIncludesTheComponent", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id AND w.component = p_component;",
			"    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id;"},
	}, false},
	{"retry-waits-for-placement", "TestRetryWaitsForAPlacementMoveInFlight", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR SHARE;`,
			`    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR KEY SHARE;`},
	}, false},
	{"retry-lock-budget", "TestRetryBehindAHeldRowLockIsBusyWithinItsBudget", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`    p_request_digest TEXT, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET lock_timeout = '2s'
`,
			`    p_request_digest TEXT, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
`},
	}, false},
	{"cancel-decides", "TestCancelOfAStoppedUnknownRunEndsIt", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    RETURN public.workflow_run_decide(p_run_id);\nEND\n$$;\n\nREVOKE",
			"    RETURN public.workflow_run_lock(p_run_id, NULL);\nEND\n$$;\n\nREVOKE"},
	}, false},
	{"digest-checked", "TestStartReplaysTheSameRequestAndRefusesAnother", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"        IF p_kind <> 'start' OR wf.request_digest IS DISTINCT FROM p_digest THEN",
			"        IF p_kind <> 'start' THEN"},
	}, false},
	{"lock-budget-joint", "TestStartBehindAHeldLockIsBusyWithinItsBudget", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			`SET lock_timeout = '2s'
AS $$
BEGIN
    BEGIN`,
			`AS $$
BEGIN
    BEGIN`},
		{"000104_workflow_run_requests.up.sql",
			`SET lock_timeout = '2s'
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;`,
			`AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;`},
	}, false},
	{"ahead-rereported-joint", "TestReportAheadOfItsAcknowledgementLeavesNoState", []sqlEdit{
		{"000103_workflow_runs.up.sql",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (NOT name_empty OR cell_acked_generation = 2),",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (true),"},
		{"000103_workflow_runs.up.sql",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0 CHECK (reported_generation BETWEEN 0 AND cell_acked_generation),",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0,"},
		{"000105_workflow_run_cell.up.sql",
			`    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;`,
			`    IF false THEN
        RETURN 'ahead';
    END IF;`},
	}, false},
	{"stale-ignored-joint", "TestStaleReportIsIgnored", []sqlEdit{
		{"000103_workflow_runs.up.sql",
			"       OR NEW.cell_acked_generation < OLD.cell_acked_generation\n       OR NEW.reported_generation < OLD.reported_generation THEN",
			"       OR NEW.cell_acked_generation < OLD.cell_acked_generation THEN"},
		{"000105_workflow_run_cell.up.sql",
			`    IF p_generation < run.reported_generation THEN
        RETURN 'stale';
    END IF;`,
			""},
	}, false},
	{"capacity", "TestStartCountsTheOpenWorkflowsAgainstThePlan", []sqlEdit{
		{"000104_workflow_run_requests.up.sql",
			"    IF open_count >= p_max_open THEN",
			"    IF false THEN"},
	}, false},
	{"gap-resets", "TestOutputDeadlineCountsOnlyObservedSlots", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    counts := pair AND prev_pair;",
			"    counts := pair;"},
	}, false},
	{"unevaluated-is-gap", "TestOutputDeadlineTreatsAnUnevaluatedSlotAsAGap", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    prev_pair := run.deadline_prev_pair AND x = run.deadline_evaluated_slot + 1;",
			"    prev_pair := run.deadline_prev_pair;"},
	}, false},
	{"fresh-check", "TestOutputDeadlineCountsOnlyObservedSlots", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x",
			"      AND true"},
	}, false},
	{"fresh-check-future", "TestOutputDeadlineCountsOnlyObservedSlots", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x + 1"},
	}, false},
	{"report-once-joint", "TestOutputDeadlineCountsOnlyObservedSlots", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			`      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.report_id = a.report_id)
      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);`,
			";"},
	}, false},
	{"probe-needed", "TestOutputDeadlineNeedsTheResultsService", []sqlEdit{
		{"000106_workflow_run_outputs.up.sql",
			"    pair := cardinality(fresh_reports) > 0 AND probed;",
			"    pair := cardinality(fresh_reports) > 0;"},
	}, false},
}

// failureLine matches the line a failing test prints: its file and line, then the message.
var failureLine = regexp.MustCompile(`(?m)^\s+\w+_test\.go:\d+: .*$`)

// Every guard of the workflow run migrations is held by a test: with the guard taken out, on
// a database of its own migrated from the mutated chain, the test that names it fails. The
// control first runs every named test on a database migrated from the chain as it is, the
// same way, and must pass: otherwise a fixture that cannot run would pass for a kill.
//
// It needs LOOP_RUNTIME_MIGRATE_BIN, the golang-migrate binary production runs, and the
// superuser connection, to create the databases; CI sets both (ci.yml, tenant-isolation).
func TestWorkflowRunGuardsAreEachHeldByATest(t *testing.T) {
	migrateBin := os.Getenv("LOOP_RUNTIME_MIGRATE_BIN")
	if migrateBin == "" {
		if auditRequired() {
			t.Fatal("LOOP_RUNTIME_MIGRATE_BIN is unset and LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 forbids skipping")
		}
		t.Skip("LOOP_RUNTIME_MIGRATE_BIN is unset (set LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 to make this a failure)")
	}
	super := dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL")
	owner := dsnOrSkip(t, "DATABASE_URL")
	api := dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL")
	worker := dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL")
	roles, err := os.ReadFile("../../internal/db/testdata/test-roles.sql")
	if err != nil {
		t.Fatal(err)
	}
	const migrations = "../../internal/db/migrations"

	var named []string
	for _, m := range workflowRunMutants {
		if !slices.Contains(named, m.Test) {
			named = append(named, m.Test)
		}
	}
	// run migrates a database of its own from dir and runs the tests that match pattern on it.
	run := func(t *testing.T, name, dir, pattern string) (string, error) {
		t.Helper()
		database := "wfr_mutant_" + strings.ReplaceAll(name, "-", "_")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		admin, err := pgx.Connect(ctx, super)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = admin.Close(context.Background()) }()
		for _, q := range []string{
			"DROP DATABASE IF EXISTS " + database + " WITH (FORCE)",
			"CREATE DATABASE " + database,
		} {
			if _, err := admin.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if c, err := pgx.Connect(ctx, super); err == nil {
				_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+database+" WITH (FORCE)")
				_ = c.Close(ctx)
			}
		})
		scoped, err := pgx.Connect(ctx, withDatabase(t, super, database))
		if err != nil {
			t.Fatal(err)
		}
		// The grants of the roles are per database: the same preparation as CI's.
		_, err = scoped.Exec(ctx, string(roles))
		_ = scoped.Close(context.Background())
		if err != nil {
			t.Fatalf("provision the roles in %s: %v", database, err)
		}
		if _, err := admin.Exec(ctx, "ALTER DATABASE "+database+" OWNER TO loop_runtime"); err != nil {
			t.Fatal(err)
		}
		up := exec.Command(migrateBin, "-path", dir, "-database", withDatabase(t, owner, database), "up")
		if out, err := up.CombinedOutput(); err != nil {
			t.Fatalf("the chain does not apply: %v\n%s", err, out)
		}
		test := exec.Command(os.Args[0], "-test.count=1", "-test.v", "-test.run", pattern)
		test.Env = append(os.Environ(),
			"DATABASE_URL="+withDatabase(t, owner, database),
			"LOOP_RUNTIME_API_DATABASE_URL="+withDatabase(t, api, database),
			"LOOP_RUNTIME_WORKER_DATABASE_URL="+withDatabase(t, worker, database),
			"LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL="+withDatabase(t, super, database),
		)
		out, err := test.CombinedOutput()
		return string(out), err
	}

	out, err := run(t, "control", migrations, "^("+strings.Join(named, "|")+")$")
	if err != nil {
		t.Fatalf("the named tests fail without a mutant, so no kill would mean anything: %v\n%s", err, out)
	}
	for _, test := range named {
		if !strings.Contains(out, "--- PASS: "+test+" ") {
			t.Fatalf("the control did not run %s:\n%s", test, out)
		}
	}

	for _, m := range workflowRunMutants {
		t.Run(m.Name, func(t *testing.T) {
			dir := t.TempDir()
			entries, err := os.ReadDir(migrations)
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{}
			for _, e := range entries {
				b, err := os.ReadFile(filepath.Join(migrations, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				files[e.Name()] = string(b)
			}
			for _, e := range m.Edits {
				src, ok := files[e.File]
				if !ok {
					t.Fatalf("no migration %s", e.File)
				}
				if n := strings.Count(src, e.From); n != 1 {
					t.Fatalf("%s holds the guard %d times, want once: %q", e.File, n, e.From)
				}
				files[e.File] = strings.Replace(src, e.From, e.To, 1)
			}
			for name, src := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := run(t, m.Name, dir, "^"+m.Test+"$")
			if err == nil {
				t.Fatalf("%s passed without the guard", m.Test)
			}
			line := failureLine.FindString(out)
			if line == "" || !strings.Contains(out, "--- FAIL: "+m.Test+" ") {
				t.Fatalf("%s did not fail on an assertion: %v\n%s", m.Test, err, out)
			}
			if strings.Contains(line, "(SQLSTATE 23") && !m.ByConstraint {
				t.Fatalf("%s failed on a constraint the mutant left, a second layer, not on the guard: %s", m.Test, line)
			}
			t.Logf("caught: %s", strings.TrimSpace(line))
		})
	}
}

// withDatabase is dsn pointed at another database of the same server.
func withDatabase(t *testing.T, dsn, database string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse a database URL: %v", err)
	}
	u.Path = "/" + database
	return fmt.Sprint(u)
}
