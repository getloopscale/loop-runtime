// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"errors"
	"time"
)

// WorkflowRunState is the state of a single execution of a workflow stage (a `run`
// component, phase 6.1 of #1062; formal/runs/WorkflowRun.tla).
type WorkflowRunState string

// The states of a run. Succeeded, Failed and Cancelled are terminal and never change.
const (
	WorkflowRunPending        WorkflowRunState = "Pending"
	WorkflowRunRunning        WorkflowRunState = "Running"
	WorkflowRunAwaitingOutput WorkflowRunState = "AwaitingOutput"
	WorkflowRunCancelling     WorkflowRunState = "Cancelling"
	WorkflowRunUnknown        WorkflowRunState = "Unknown"
	WorkflowRunSucceeded      WorkflowRunState = "Succeeded"
	WorkflowRunFailed         WorkflowRunState = "Failed"
	WorkflowRunCancelled      WorkflowRunState = "Cancelled"
)

// Terminal reports whether the state is one a run never leaves.
func (s WorkflowRunState) Terminal() bool {
	return s == WorkflowRunSucceeded || s == WorkflowRunFailed || s == WorkflowRunCancelled
}

// JobCondition is the terminal condition of a run's Job as the cell reports it.
type JobCondition string

// The Job's conditions. A Job reaches at most one of Complete and Failed, and keeps it.
const (
	JobConditionNone     JobCondition = "none"
	JobConditionComplete JobCondition = "complete"
	JobConditionFailed   JobCondition = "failed"
)

// PodOutcome is how a pod the start gate admitted ended, as the cell reports it.
type PodOutcome string

// The outcomes of a pod. PodLost is a pod whose node was fenced before the kubelet reported
// a final phase: it ended, and whether it succeeded can never be known.
const (
	PodSucceeded PodOutcome = "succeeded"
	PodFailed    PodOutcome = "failed"
	PodLost      PodOutcome = "lost"
)

// The cell generations of a run: what the cell must hold.
const (
	// RunCellCreate asks the cell for the WorkflowRun.
	RunCellCreate = 1
	// RunCellStop asks the cell to stop the run: a cancellation, a run held as Unknown, or
	// the run's terminal.
	RunCellStop = 2
)

// RunReportOutcome is what the API did with a cell's report.
type RunReportOutcome string

// The outcomes of a report. A report ahead of its generation's acknowledgement leaves no
// state, and the agent reports its latest facts again; a report of an older generation than
// an accepted one is ignored.
const (
	RunReportAccepted RunReportOutcome = "accepted"
	RunReportAhead    RunReportOutcome = "ahead"
	RunReportStale    RunReportOutcome = "stale"
)

// MaxWorkflowStages bounds the stages of one workflow.
const MaxWorkflowStages = 16

var (
	// ErrRunEnvironmentNotFound is returned for an environment UUID with no live
	// environment in the tenant.
	ErrRunEnvironmentNotFound = errors.New("run environment not found")
	// ErrRunRequestConflict is returned when an operation ID already recorded another
	// request in the environment. The API answers it with 409.
	ErrRunRequestConflict = errors.New("the operation ID already started a different request")
	// ErrRunNotFound is returned for a run or output outside the caller's scope, or a run
	// outside the reporting cell.
	ErrRunNotFound = errors.New("run not found")
	// ErrRunIntegrity is returned for a report or an output that contradicts what the run
	// recorded: another WorkflowRun or Job UID, a Job condition or pod outcome that flipped,
	// another object for the same pod or key, a pod the gate admitted for another Job.
	ErrRunIntegrity = errors.New("the report contradicts what the run recorded")
	// ErrRunTransitionNotAllowed is returned when the run's state does not allow the
	// transition, such as resolving a run that may still prove a success.
	ErrRunTransitionNotAllowed = errors.New("the run's state does not allow the transition")
	// ErrRunRetryNotAllowed is returned for a new attempt of a run that has not ended as
	// Failed or Cancelled, still holds its capacity, or was already retried.
	ErrRunRetryNotAllowed = errors.New("the run cannot be retried")
	// ErrRunPlacementMoved is returned for a new attempt after the environment's placement
	// moved since the previous one, even back to the same cell.
	ErrRunPlacementMoved = errors.New("the environment's placement moved since the previous attempt")
	// ErrRunConcurrencyLimit is returned when the tenant holds as many open workflows as
	// its plan allows.
	ErrRunConcurrencyLimit = errors.New("the plan allows no more open workflows")
	// ErrRunBusy is returned when another request held the lock of the same identity, or of
	// the tenant's capacity, past the wait a request is allowed, or when PostgreSQL rolled
	// back a transaction that deadlocked with another. Sending the request again later, in a
	// new transaction, can succeed: the API answers it with 503 and Retry-After.
	ErrRunBusy = errors.New("another request holds a lock the request needs")
	// ErrRunEnvironmentRecovering is returned while the run's environment recovers from a
	// database restore: no run starts or is retried in it, and no run of it ends. The same
	// request can succeed once the environment serves again: the API answers it with 503
	// and Retry-After, and the cell's agent reports again.
	ErrRunEnvironmentRecovering = errors.New("the run's environment is recovering from a database restore")
	// ErrRunInvalidRequest is returned for a request the store refuses before any
	// statement, or the database refuses for its arguments. Sending it again cannot succeed.
	ErrRunInvalidRequest = errors.New("the run request is malformed")
	// ErrRunWorkerCallNotAlone is returned when the worker calls a run function in a
	// transaction that already wrote or locked a row.
	ErrRunWorkerCallNotAlone = errors.New("the worker's run call does not run in a transaction of its own")
)

// WorkflowStage is one stage of a workflow request: the run component it executes, the
// capacity a run of it holds and the executable snapshot the API resolved from the revision.
type WorkflowStage struct {
	Component string
	// ActiveDeadline bounds the program's execution (the Job's activeDeadlineSeconds), in
	// whole seconds.
	ActiveDeadline time.Duration
	CPUMillis      int64
	MemoryBytes    int64
	Snapshot       []byte
}

// StartWorkflowRequest starts a workflow from the run definitions of one delivery revision.
// The caller resolved the plan's policy before: a plan without an output deadline or an
// output retention never reaches the store.
type StartWorkflowRequest struct {
	TenantID       string
	EnvironmentUID string
	// OperationID identifies the request with the environment and the first stage's
	// component: the same identity and digest get the workflow already started; the same
	// identity with another digest is refused.
	OperationID   string
	RequestDigest string
	Revision      int64
	Stages        []WorkflowStage
	// OutputDeadline is how long a completed program has to confirm its output, counted in
	// slots of DeadlineSlot only while the cell reports and the results service answers.
	// It is rounded up to whole slots.
	OutputDeadline time.Duration
	// DeadlineSlot is the length of a slot of the deadline's clock, in whole milliseconds
	// from one second to one hour. The cell's agent stamps its reports with slots of it.
	DeadlineSlot time.Duration
	// OutputRetention is how long confirmed outputs are kept, in whole seconds.
	OutputRetention time.Duration
	// MaxOpenWorkflows is the plan's limit on the tenant's open workflows.
	MaxOpenWorkflows int
}

// RetryRunRequest starts a new attempt of a stage that ended without success.
type RetryRunRequest struct {
	TenantID         string
	PreviousRunID    string
	OperationID      string
	RequestDigest    string
	MaxOpenWorkflows int
}

// StartedRun is what a start or a retry recorded.
type StartedRun struct {
	// Replayed is true when the operation had already started this run.
	Replayed   bool
	WorkflowID string
	RunID      string
}

// WorkflowRun is a run as the store records it.
type WorkflowRun struct {
	RunID               string
	TenantID            string
	WorkflowID          string
	Stage               int
	Attempt             int
	PreviousRunID       string
	InputOutputID       string
	EnvironmentUID      string
	Component           string
	CellID              string
	PlacementEpoch      int64
	State               WorkflowRunState
	UnknownReason       string
	FailureReason       string
	CellGeneration      int
	CellAckedGeneration int
	WorkflowRunUID      string
	JobUID              string
	JobCondition        JobCondition
	JobGone             bool
	RunGone             bool
	ConditionLost       bool
	NameEmpty           bool
	DeadlineCredit      int
	DeadlineExpired     bool
	WinnerOutputID      string
	ReservationReleased bool
}

// DueRun is a run whose current generation the cell's agent has not acknowledged, with what
// the agent needs to write it.
type DueRun struct {
	RunID                 string
	TenantID              string
	WorkflowID            string
	Stage                 int
	Attempt               int
	EnvironmentUID        string
	Component             string
	Generation            int
	ActiveDeadlineSeconds int
	DeadlineSlot          time.Duration
	Snapshot              []byte
	SnapshotDigest        string
	// The previous stage's winning output the run reads; empty for a first stage.
	InputObjectKey     string
	InputObjectVersion string
	InputDigest        string
}

// RunPodReport is the final phase of one pod of the run, as the cell sees it.
type RunPodReport struct {
	UID     string
	JobUID  string
	Outcome PodOutcome
}

// RunCellReport is what the cell observed of a run after it applied Generation.
type RunCellReport struct {
	CellID     string
	RunID      string
	Generation int
	// ReportID identifies the report: the output deadline counts each report for one slot
	// at most.
	ReportID string
	// StampSlot is the slot of the agent's clock, in the workflow's DeadlineSlot, the report
	// was made in.
	StampSlot int64
	// The agent reads what a report says it was made after before it reads what is absent:
	// the WorkflowRun (its UID, the Job it persisted, the condition in its status) and its own
	// stop first, then the Job at the run's name. An absence then holds for the facts reported
	// with it (WorkflowRun.tla, GoneNeedsAdopted and EmptyNeedsStop).
	//
	// WorkflowRunUID is the UID of the run's WorkflowRun; empty when it is gone.
	WorkflowRunUID string
	// PersistedJobUID is the Job UID the WorkflowRun persisted; empty before it has one.
	PersistedJobUID string
	// JobAtName is the UID of the Job at the run's name; empty when there is none.
	JobAtName string
	// JobCondition is a terminal condition of Job ConditionOf, read from the Job or from the
	// WorkflowRun's status.
	JobCondition JobCondition
	ConditionOf  string
	// ConditionLost is true when the bound Job is gone and no WorkflowRun status holds its
	// terminal condition. Once the store records it, a terminal condition that arrives later
	// is ignored: the decisions taken on the loss (a sealed key, a resolution) stand.
	ConditionLost bool
	Pods          []RunPodReport
}

// RunOutput is an object a producer wrote under its own key, as the results service read
// it back from the store.
type RunOutput struct {
	RunID          string
	JobUID         string
	PodUID         string
	ObjectKey      string
	ObjectVersion  string
	SizeBytes      int64
	Digest         string
	DeclaredSize   int64
	DeclaredDigest string
}

// RunIntent is an upload intent the results service has not resolved: its key holds the
// producer's object, the service's seal, or nothing yet.
type RunIntent struct {
	RunID    string
	TenantID string
	JobUID   string
	PodUID   string
}

// RecordedRunOutput is an output as the store recorded it.
type RecordedRunOutput struct {
	OutputID string
	TenantID string
	RunOutput
}

// RunOutputToCollect is a losing output of an ended run whose key does not hold a recorded
// tombstone yet. Collected is true once the collection marked it, before the tombstone.
type RunOutputToCollect struct {
	OutputID      string
	RunID         string
	TenantID      string
	PodUID        string
	ObjectKey     string
	ObjectVersion string
	Collected     bool
}
