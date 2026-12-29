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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// sqlEdit replaces the only copy of From in File, a migration, with To.
type sqlEdit struct{ File, From, To string }

// mutant takes guards out with Edits; Test must then fail on the assertion whose message
// holds Want, the behaviour the guard keeps. A failure elsewhere (a fixture, a timeout, a
// connection) does not count. A test that fails on a constraint or trigger the mutant left
// (SQLSTATE class 23) caught a second layer, not the guard, unless ByConstraint says that
// refusal is the failure the guard prevents.
type mutant struct {
	Name         string
	Test         string
	Want         string
	Edits        []sqlEdit
	ByConstraint bool
}

// workflowRunMutants each take one guard of the workflow run migrations out, and name the
// test (workflow_runs_test.go, workflow_run_reports_test.go) that must then fail. A joint mutant takes out every copy of a
// guard the schema holds twice, such as a check and the constraint behind it.
var workflowRunMutants = []mutant{
	{"success-needs-bound", "TestSuccessNeedsTheBoundJob", "an intact output of another Job: the run is Succeeded (), want AwaitingOutput", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`,
			"      AND p.state IN"},
	}, false},
	{"success-needs-pod", "TestTwoStageWorkflowPassesTheConfirmedOutput", "an output whose producer's outcome is not known: the run is Succeeded (), want AwaitingOutput", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"IF first_output IS NOT NULL AND first_succeeded THEN",
			"IF first_output IS NOT NULL THEN"},
	}, false},
	{"success-needs-intact", "TestSuccessNeedsIntactOutputOfASucceededProducerAndAComplete", "the winner is the output of pod-a, want pod-b's", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`    WHERE o.run_id = run.run_id AND o.intact
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`,
			`    WHERE o.run_id = run.run_id
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN`},
	}, false},
	{"success-needs-complete", "TestAnUnknownRunWithAnEligibleOutputWaitsForComplete", "an eligible output and no Complete read: the run is Succeeded (), want Unknown", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') THEN"},
	}, false},
	{"success-first-recorded", "TestFirstRecordedOutputWins", "a later output while the earlier producer runs: the run is Succeeded (), want AwaitingOutput", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`      AND p.state IN ('admitted', 'succeeded')
    ORDER BY o.record_seq`,
			`      AND p.state = 'succeeded'
    ORDER BY o.record_seq`},
	}, false},
	{"cancel-blocks-success-joint", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", "a provable success after the cancel: the run is Succeeded (), want Cancelling", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN",
			"    IF run.state IN ('AwaitingOutput', 'Unknown', 'Cancelling') AND run.job_condition = 'complete' THEN"},
		{"000108_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Succeeded')) THEN"},
	}, false},
	{"cancel-blocks-job-fail-joint", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", "a Failed Job after the cancel: the run is Failed (JobFailed), want Cancelling", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"    IF run.state IN ('Running', 'Unknown') AND run.job_condition = 'failed' THEN",
			"    IF run.state IN ('Running', 'Unknown', 'Cancelling') AND run.job_condition = 'failed' THEN"},
		{"000108_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Failed')) THEN"},
	}, false},
	{"cancel-blocks-grant", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", "the results service may renew an authorization after the cancel", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    IF run.state NOT IN ('Running', 'AwaitingOutput')",
			"    IF run.state NOT IN ('Running', 'AwaitingOutput', 'Cancelling')"},
	}, false},
	{"grant-needs-admitted", "TestGateAdmitsOnlyTheBoundJob", "the results service may authorize a pod whose outcome is known (GrantNeedsAdmitted)", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"                        AND p.state = 'admitted') THEN",
			"                        ) THEN"},
	}, false},
	{"cancel-needs-no-job", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", "every outcome with a Job still at the run's name: the run is Cancelled (), want Cancelling", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`    SELECT run.cell_acked_generation = 2 AND run.name_empty
`,
			`    SELECT run.cell_acked_generation = 2
`},
	}, false},
	{"cancel-needs-outcomes", "TestCancellingBlocksDecisionsUntilTheCellReportsTheStop", "the name empty with an admitted pod without its outcome: the run is Cancelled (), want Cancelling", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = run.run_id AND p.state = 'admitted')
$$;`,
			`
$$;`},
	}, false},
	{"cancel-needs-stop-joint", "TestReportAheadOfItsAcknowledgementLeavesNoState", "a report of an unacknowledged stop left the run Cancelled", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"    SELECT run.cell_acked_generation = 2 AND run.name_empty",
			"    SELECT run.name_empty"},
		{"000110_workflow_run_cell.up.sql",
			`    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;`,
			`    IF false THEN
        RETURN 'ahead';
    END IF;`},
		{"000108_workflow_runs.up.sql",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (NOT name_empty OR cell_acked_generation = 2),",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (true),"},
		{"000108_workflow_runs.up.sql",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0 CHECK (reported_generation BETWEEN 0 AND cell_acked_generation),",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0,"},
	}, false},
	{"start-gate-checks-job", "TestGateAdmitsOnlyTheBoundJob", "the gate admitted a pod of another Job into a Running run", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"    ELSIF NOT (run.state = 'Running' AND run.job_uid = p_job_uid) THEN",
			"    ELSIF NOT (run.state = 'Running') THEN"},
	}, false},
	{"resolve-cond", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", "a resolution while the condition may still be read: got <nil>, want the run's state does not allow the transition", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN",
			"       THEN"},
	}, false},
	{"resolve-cond-without-job", "TestAPendingRunWhoseWorkflowRunIsGoneCanBeResolved", "a resolution of an Unknown run with no Job bound:", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN",
			"       OR (run.job_condition = 'none' AND NOT run.condition_lost) THEN"},
	}, false},
	{"resolve-outcomes", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", "a resolution with an admitted pod still running: got <nil>, want the run's state does not allow the transition", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`    IF run.state <> 'Unknown'
       OR EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted')`,
			"    IF run.state <> 'Unknown'"},
	}, false},
	{"resolve-intents", "TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess", "a resolution with an open upload intent: got <nil>, want the run's state does not allow the transition", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`       OR EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       OR (run.job_condition = 'complete'`,
			"       OR (run.job_condition = 'complete'"},
	}, false},
	{"deadline-intents", "TestOutputDeadlineWaitsForIntentsAndKeepsLostEvidenceUnknown", "with an open intent the deadline left the run Failed, expired true; want AwaitingOutput, expired", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
`,
			`
`},
	}, false},
	{"deadline-pods-joint", "TestOutputDeadlineWaitsForIntentsAndKeepsLostEvidenceUnknown", "with a fenced producer the deadline left the run Failed (OutputDeadline), want Unknown (EvidenceLost)", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"                   WHERE i.run_id = p_run_id AND p.state = 'lost') THEN",
			"                   WHERE false) THEN"},
		{"000112_workflow_run_decisions.up.sql",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed', 'lost')) THEN"},
	}, false},
	{"deadline-pods-admitted-joint", "TestOutputDeadlineWaitsForTheOutcomeOfAProducer", "with a producer that recorded an output and has no outcome the deadline left the run Failed, expired true", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"                       WHERE i.run_id = p_run_id AND p.state = 'admitted') THEN",
			"                       WHERE false) THEN"},
		{"000112_workflow_run_decisions.up.sql",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN",
			"                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed', 'admitted')) THEN"},
	}, false},
	{"cancel-blocks-deadline-joint", "TestCancellingBlocksTheDeadline", "a deadline that ran out before the cancel: the run is Failed (OutputDeadline), want Cancelling", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			"    IF run.state = 'AwaitingOutput' AND run.deadline_expired",
			"    IF run.state IN ('AwaitingOutput', 'Cancelling') AND run.deadline_expired"},
		{"000108_workflow_runs.up.sql",
			"        ('Cancelling', 'Cancelled')) THEN",
			"        ('Cancelling', 'Cancelled'), ('Cancelling', 'Failed')) THEN"},
	}, false},
	{"release-needs-outcomes", "TestReleaseWaitsForEveryAdmittedPod", "the reservation went while an admitted pod's outcome is unknown", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`       AND run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted') THEN`,
			`       AND run.cell_acked_generation = 2 AND run.name_empty THEN`},
	}, false},
	{"gone-needs-adopted", "TestAReportMadeBeforeTheJobDoesNotLoseIt", "a report made before the Job existed: the run is Unknown (JobLost), want Running", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			`        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid
                                  AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid
                                       OR p_workflow_run_uid IS NULL)),`,
			`        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid),`},
	}, false},
	{"latest-name-decides", "TestAStopReportOfAnEmptyNameGivesWayToANewerOne", "a Job at the name in the latest report: the run is Cancelled (), want Cancelling", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,",
			"        name_empty = r.name_empty OR (p_generation = 2 AND p_job_at_name IS NULL),"},
	}, false},
	{"empty-needs-stop", "TestAReportMadeBeforeTheStopDoesNotEmptyTheName", "a report made before the stop: the run is Cancelled (), want Cancelling", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,",
			"        name_empty = CASE WHEN run.cell_acked_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,"},
	}, false},
	{"recorded-reads-only-retries", "TestAStartCommittedBetweenTheTwoReadsOfARequestIsAReplay", "the second start got {Replayed:false", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component
      AND r.previous_run_id IS NOT NULL;`,
			`    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component;`},
	}, false},
	{"one-report-per-stamp", "TestOutputDeadlineCountsOnlyObservedSlots", "same-stamp: the run is Failed with 1 slots counted, want AwaitingOutput", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			`      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);`,
			";"},
	}, false},
	{"lost-is-final-joint", "TestAConditionArrivingAfterItsLossIsIgnored", "a Complete after the loss left the run AwaitingOutput with condition complete, want Unknown with none", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"r.job_condition = 'none' AND NOT r.condition_lost\n",
			"r.job_condition = 'none'\n"},
		{"000108_workflow_runs.up.sql",
			"CHECK (NOT condition_lost OR (job_gone AND job_condition = 'none')),",
			"CHECK (NOT condition_lost OR job_gone),"},
	}, false},
	{"lost-after-read-ignored", "TestALostConditionAfterTheConditionWasReadIsIgnored", "violates check constraint \"workflow_runs_condition_lost\"", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"            OR (p_condition_lost AND r.job_uid IS NOT NULL AND r.job_condition = 'none'\n",
			"            OR (p_condition_lost AND r.job_uid IS NOT NULL\n"},
	}, true},
	{"retry-locks-environment-first", "TestRetryAndADeliveryOnItsEnvironmentDoNotDeadlock", "deadlock detected", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    -- in the delivery functions that lock it and then cancel the runs in it.
    SELECT`,
			`    -- in the delivery functions that lock it and then cancel the runs in it.
    prev := public.workflow_run_lock(p_previous_run_id, NULL);
    SELECT`},
	}, false},
	{"outbox-until-ack", "TestARunStaysDueUntilItsAcknowledgement", "a run whose create was not acknowledged is not due on every pull", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"    RETURN QUERY\n    SELECT r.run_id, r.tenant_id",
			"    RETURN QUERY\n    WITH sent AS (UPDATE public.workflow_runs u SET cell_acked_generation = u.cell_generation\n" +
				"        WHERE u.cell_id = p_cell_id AND u.cell_acked_generation < u.cell_generation RETURNING u.run_id)\n" +
				"    SELECT r.run_id, r.tenant_id"},
	}, false},
	{"collect-reads-under-lock", "TestConcurrentCollectionsOfAnOutputAgree", "a collection of a losing output got false", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			`    -- Read again under the run's lock: a concurrent collection may have marked it since.
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
`,
			""},
	}, true},
	{"seal-waits-deadline", "TestSealAndCollectionKeepWhatCanStillWin", "may seal the key of a succeeded producer while its run awaits the output: true, <nil>", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"          AND (p.state <> 'succeeded' OR public.workflow_run_key_of_no_use(run)))",
			"          )"},
	}, false},
	{"keep-winner", "TestSealAndCollectionKeepWhatCanStillWin", "collected the winner: true, <nil>", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    IF run.terminal_at IS NULL OR run.winner_output_id IS NOT DISTINCT FROM p_output_id",
			"    IF run.terminal_at IS NULL"},
	}, false},
	{"collect-after-terminal", "TestSealAndCollectionKeepWhatCanStillWin", "collected an output of a run that has not ended: true, <nil>", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    IF run.terminal_at IS NULL OR run.winner_output_id",
			"    IF run.winner_output_id"},
	}, false},
	{"retry-after-release", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", "a retry of an attempt that still holds its capacity: got <nil>, want the run cannot be retried", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL",
			"    IF prev.state NOT IN ('Failed', 'Cancelled')"},
	}, false},
	{"retry-after-terminal-joint", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", "a retry of a Running attempt: got <nil>, want the run cannot be retried", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL",
			"    IF false"},
		{"000108_workflow_runs.up.sql",
			"CREATE UNIQUE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)",
			"CREATE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)"},
	}, false},
	{"placement-epoch", "TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement", "a retry after the placement moved and came back to the same cell: got <nil>, want the environment's placement moved since the previous attempt", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    IF (env.cell_id, env.placement_epoch) IS DISTINCT FROM (prev.cell_id, prev.placement_epoch) THEN",
			"    IF env.cell_id IS DISTINCT FROM prev.cell_id THEN"},
	}, false},
	{"replay-recheck-joint", "TestConcurrentStartReadsAgainUnderTheLock", "the second request got {Replayed:false", []sqlEdit{
		{"000108_workflow_runs.up.sql",
			"    CONSTRAINT workflows_operation UNIQUE (environment_uid, operation_id, component),\n",
			""},
		{"000108_workflow_runs.up.sql",
			"CREATE UNIQUE INDEX uq_workflow_runs_request ON workflow_runs",
			"CREATE INDEX uq_workflow_runs_request ON workflow_runs"},
		{"000109_workflow_run_requests.up.sql",
			`    -- the first read and the lock.
    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);`,
			`    -- the first read and the lock.
    prior := NULL;`},
	}, false},
	{"retry-replay-recheck", "TestRetryReplaysTheSameRequestAndRefusesAnother", "the second retry got {Replayed:false", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    -- the first read and the lock.
    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);`,
			`    -- the first read and the lock.
    prior := NULL;`},
	}, false},
	{"retry-digest-checked", "TestRetryReplaysTheSameRequestAndRefusesAnother", "the same retry operation with another digest: got <nil>, want the operation ID already started a different request", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"        IF p_kind <> 'retry' OR run.request_digest IS DISTINCT FROM p_digest",
			"        IF p_kind <> 'retry'"},
	}, false},
	{"identity-component", "TestStartIdentityIncludesTheComponent", "started workflow", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id AND w.component = p_component;",
			"    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id;"},
	}, false},
	{"retry-waits-for-placement", "TestRetryWaitsForAPlacementMoveInFlight", "the retry did not wait for the placement move in flight: <nil>", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR SHARE;`,
			`    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR KEY SHARE;`},
	}, false},
	{"retry-lock-budget", "TestRetryBehindAHeldRowLockIsBusyWithinItsBudget", "a retry behind a held workflow lock: got", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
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
	{"cancel-decides", "TestCancelOfAStoppedUnknownRunEndsIt", "the cancel of an Unknown run the cell reported stopped: the run is Cancelling (), want Cancelled", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    RETURN public.workflow_run_decide(p_run_id);\nEND\n$$;\n\nREVOKE",
			"    RETURN public.workflow_run_lock(p_run_id, NULL);\nEND\n$$;\n\nREVOKE"},
	}, false},
	{"digest-checked", "TestStartReplaysTheSameRequestAndRefusesAnother", "the same operation with another digest: got <nil>, want the operation ID already started a different request", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"        IF p_kind <> 'start' OR wf.request_digest IS DISTINCT FROM p_digest THEN",
			"        IF p_kind <> 'start' THEN"},
	}, false},
	{"lock-budget-joint", "TestStartBehindAHeldLockIsBusyWithinItsBudget", "a start behind a held lock: got", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`SET lock_timeout = '2s'
AS $$
BEGIN
    BEGIN`,
			`AS $$
BEGIN
    BEGIN`},
		{"000109_workflow_run_requests.up.sql",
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
	{"ahead-rereported-joint", "TestReportAheadOfItsAcknowledgementLeavesNoState", "a report of an unacknowledged stop was accepted, want ahead", []sqlEdit{
		{"000108_workflow_runs.up.sql",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (NOT name_empty OR cell_acked_generation = 2),",
			"    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (true),"},
		{"000108_workflow_runs.up.sql",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0 CHECK (reported_generation BETWEEN 0 AND cell_acked_generation),",
			"    reported_generation     SMALLINT    NOT NULL DEFAULT 0,"},
		{"000110_workflow_run_cell.up.sql",
			`    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;`,
			`    IF false THEN
        RETURN 'ahead';
    END IF;`},
	}, false},
	{"stale-ignored-joint", "TestStaleReportIsIgnored", "a create report after the stop's report was accepted, want stale", []sqlEdit{
		{"000108_workflow_runs.up.sql",
			"       OR NEW.cell_acked_generation < OLD.cell_acked_generation\n       OR NEW.reported_generation < OLD.reported_generation THEN",
			"       OR NEW.cell_acked_generation < OLD.cell_acked_generation THEN"},
		{"000110_workflow_run_cell.up.sql",
			`    IF p_generation < run.reported_generation THEN
        RETURN 'stale';
    END IF;`,
			""},
	}, false},
	{"capacity", "TestStartCountsTheOpenWorkflowsAgainstThePlan", "a second open workflow on a plan of one: got <nil>, want the plan allows no more open workflows", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    IF open_count >= p_max_open THEN",
			"    IF false THEN"},
	}, false},
	{"gap-resets", "TestOutputDeadlineCountsOnlyObservedSlots", "gap: the run is Failed with 1 slots counted, want AwaitingOutput", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    counts := pair AND prev_pair;",
			"    counts := pair;"},
	}, false},
	{"unevaluated-is-gap", "TestOutputDeadlineTreatsAnUnevaluatedSlotAsAGap", "went unevaluated the run is Failed", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    prev_pair := run.deadline_prev_pair AND x = run.deadline_evaluated_slot + 1;",
			"    prev_pair := run.deadline_prev_pair;"},
	}, false},
	{"fresh-check", "TestOutputDeadlineCountsOnlyObservedSlots", "old-stamp: the run is Failed with 1 slots counted, want AwaitingOutput", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x",
			"      AND true"},
	}, false},
	{"fresh-check-future", "TestOutputDeadlineCountsOnlyObservedSlots", "future-stamp: the run is Failed with 1 slots counted, want AwaitingOutput", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x",
			"      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x + 1"},
	}, false},
	{"report-once-joint", "TestOutputDeadlineCountsOnlyObservedSlots", "same-report: the run is Failed", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			`      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.report_id = a.report_id)
      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);`,
			";"},
	}, false},
	{"probe-needed", "TestOutputDeadlineNeedsTheResultsService", "a slot without a probe left the run Failed with 1 counted, want AwaitingOutput with none", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"    pair := cardinality(fresh_reports) > 0 AND probed;",
			"    pair := cardinality(fresh_reports) > 0;"},
	}, false},
	{"read-committed-start", "TestARequestOutsideReadCommittedIsRefused", "a start in REPEATABLE READ", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`        RAISE EXCEPTION 'workflow_start takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();`,
			`        RAISE EXCEPTION 'workflow_start takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;`},
	}, false},
	{"read-committed-retry", "TestARequestOutsideReadCommittedIsRefused", "a retry in REPEATABLE READ", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`        RAISE EXCEPTION 'workflow_retry takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();`,
			`        RAISE EXCEPTION 'workflow_retry takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;`},
	}, false},
	{"capacity-serialized", "TestConcurrentStartsOnAPlanOfOneAdmitOne", "both starts of a plan of one were admitted", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    PERFORM public.workflow_request_lock('workflow-capacity/' || p_tenant_id);
`,
			""},
	}, false},
	{"retry-counts-other-workflows", "TestARetryOfALaterStageDoesNotCountItsWorkflowTwice", "a retry of the second stage while the first holds", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			"    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, prev.workflow_id);",
			"    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, NULL);"},
	}, false},
	// The attempts' unique key refuses the insert too, as a constraint violation instead of
	// LW007: the refusal the guard gives is the one a caller can act on.
	{"retry-of-newest", "TestRetryOfAnOlderAttemptIsRefused", "a retry of an older attempt", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL
       OR EXISTS (SELECT 1 FROM public.workflow_runs r
                  WHERE r.workflow_id = prev.workflow_id AND r.stage = prev.stage AND r.attempt > prev.attempt) THEN`,
			"    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL THEN"},
	}, true},
	{"release-needs-no-job", "TestReleaseWaitsForTheNameToEmpty", "the reservation went with a Job at the run's name", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`       AND run.cell_acked_generation = 2 AND run.name_empty
`,
			`       AND run.cell_acked_generation = 2
`},
	}, false},
	{"intact-needs-size", "TestAnOutputOfAnotherSizeIsNotIntact", "an output of another size than declared won", []sqlEdit{
		{"000108_workflow_runs.up.sql",
			"GENERATED ALWAYS AS (digest = declared_digest AND size_bytes = declared_size) STORED",
			"GENERATED ALWAYS AS (digest = declared_digest) STORED"},
	}, false},
	{"report-once-by-id", "TestOutputDeadlineCountsOnlyObservedSlots", "same-report-new-stamp: the run is Failed", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			`      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.report_id = a.report_id)
      -- OneReportPerSlot`,
			"      -- OneReportPerSlot"},
	}, false},
	{"deadline-rows-go-on-expiry", "TestTheDeadlineKeepsNoRowsItWillNotRead", "after the deadline ran out the run keeps", []sqlEdit{
		{"000111_workflow_run_outputs.up.sql",
			"(a.arrived_slot <= x OR expired);",
			"a.arrived_slot <= x;"},
		{"000111_workflow_run_outputs.up.sql",
			"(u.stamp_slot + 1 < x OR expired);",
			"u.stamp_slot + 1 < x;"},
	}, false},
	{"no-arrival-after-expiry", "TestTheDeadlineKeepsNoRowsItWillNotRead", "a report after the deadline ran out left", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			"    IF run.state = 'AwaitingOutput' AND NOT run.deadline_expired THEN",
			"    IF run.state = 'AwaitingOutput' THEN"},
	}, false},
	{"rows-go-when-awaiting-ends", "TestTheDeadlineKeepsNoRowsItWillNotRead", "the rows of a run that left AwaitingOutput", []sqlEdit{
		{"000110_workflow_run_cell.up.sql",
			`    ELSE
        DELETE FROM public.workflow_run_report_arrivals a WHERE a.run_id = p_run_id;
        DELETE FROM public.workflow_run_reports_used u WHERE u.run_id = p_run_id;
    END IF;`,
			"    END IF;"},
	}, false},
	{"restore-fences-start", "TestNoRunStartsOrIsRetriedWhileItsEnvironmentRecovers", "a start during a restore", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    -- A replay answers what was recorded; a new run waits for the environment to serve again.
    IF env.recovery_mode <> 'serving' THEN`,
			`    -- A replay answers what was recorded; a new run waits for the environment to serve again.
    IF false THEN`},
	}, false},
	{"restore-fences-retry", "TestNoRunStartsOrIsRetriedWhileItsEnvironmentRecovers", "a retry during a restore", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run is retried until recovery ends'`,
			`    IF false THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run is retried until recovery ends'`},
	}, false},
	{"restore-fences-end", "TestARunEndsOnlyOnceItsEnvironmentServesAgain", "a report that would end a run during a restore", []sqlEdit{
		{"000112_workflow_run_decisions.up.sql",
			`    IF FOUND AND mode <> 'serving' THEN`,
			`    IF false THEN`},
	}, false},
	{"decision-waits-for-restore", "TestADecisionWaitsForARestoreInFlight", "a decision during a restore in flight left the run Failed", []sqlEdit{
		{"000109_workflow_run_requests.up.sql",
			`    PERFORM 1 FROM public.delivery_environments e WHERE e.environment_uid = env_uid FOR KEY SHARE;
`,
			""},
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
// workflowRunMutantShard returns the indexes of workflowRunMutants that one run of
// TestWorkflowRunGuardsAreEachHeldByATest keeps, from MUTATIONTEST_SHARD as
// operators/internal/mutationtest reads it: "i/n" keeps the mutants whose index leaves i when
// divided by n, so the n runs together run each mutant once, and the empty value keeps them
// all. Each run applies the control first. A run of every mutant on one package outgrows the
// ten minutes go test gives it on a shared runner (the heavy-run gate, #1953).
func workflowRunMutantShard(value string) ([]int, error) {
	index, count := 0, 1
	if value != "" {
		i, n, ok := strings.Cut(value, "/")
		var errI, errN error
		index, errI = strconv.Atoi(i)
		count, errN = strconv.Atoi(n)
		if !ok || errI != nil || errN != nil || count < 1 || index < 0 || index >= count {
			return nil, fmt.Errorf("MUTATIONTEST_SHARD=%q: want i/n with 0 <= i < n, such as 0/3", value)
		}
	}
	var kept []int
	for m := range workflowRunMutants {
		if m%count == index {
			kept = append(kept, m)
		}
	}
	return kept, nil
}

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

	kept, err := workflowRunMutantShard(os.Getenv("MUTATIONTEST_SHARD"))
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range kept {
		m := workflowRunMutants[i]
		t.Run(m.Name, func(t *testing.T) {
			if m.Want == "" {
				t.Fatal("the mutant names no assertion its test must fail on")
			}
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
			if !strings.Contains(out, "--- FAIL: "+m.Test+" ") {
				t.Fatalf("%s did not fail on an assertion: %v\n%s", m.Test, err, out)
			}
			var line string
			for _, l := range failureLine.FindAllString(out, -1) {
				if strings.Contains(l, m.Want) {
					line = l
					break
				}
			}
			if line == "" {
				t.Fatalf("%s failed, but not on the assertion %q:\n%s", m.Test, m.Want, out)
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
