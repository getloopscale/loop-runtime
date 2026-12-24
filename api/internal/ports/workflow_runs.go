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

// PodOutcome is how a pod of a run's Job ended.
type PodOutcome string

// The outcomes of a pod.
const (
	PodSucceeded PodOutcome = "succeeded"
	PodFailed    PodOutcome = "failed"
)

// The cell generations of a run: what the cell must hold.
const (
	// RunCellCreate asks the cell for the WorkflowRun.
	RunCellCreate = 1
	// RunCellStop asks the cell to stop the WorkflowRun: a cancellation, or the run's terminal.
	RunCellStop = 2
)

// MaxWorkflowStages bounds the stages of one workflow.
const MaxWorkflowStages = 16

var (
	// ErrRunEnvironmentNotFound is returned for an environment UUID with no live
	// environment in the tenant.
	ErrRunEnvironmentNotFound = errors.New("run environment not found")
	// ErrRunRequestConflict is returned when an operation ID already started a workflow or
	// a run for another request.
	ErrRunRequestConflict = errors.New("the operation ID already started a different request")
	// ErrRunNotFound is returned for a run outside the caller's scope, or outside the
	// reporting cell.
	ErrRunNotFound = errors.New("run not found")
	// ErrRunIntegrity is returned for a report or an output that contradicts what the run
	// recorded: another WorkflowRun or Job UID, a Job condition or pod outcome that flipped,
	// another object for the same pod or key, a stop reported before it was acknowledged.
	ErrRunIntegrity = errors.New("the report contradicts what the run recorded")
	// ErrRunTransitionNotAllowed is returned when the run's state does not allow the
	// transition, such as resolving a run that is not Unknown.
	ErrRunTransitionNotAllowed = errors.New("the run's state does not allow the transition")
	// ErrRunRetryNotAllowed is returned for a new attempt of a run that has not ended as
	// Failed or Cancelled, whose cell has not reported it stopped with nothing running, or
	// that was already retried.
	ErrRunRetryNotAllowed = errors.New("the run cannot be retried")
	// ErrRunConcurrencyLimit is returned when the tenant holds as many open workflows as
	// its plan allows.
	ErrRunConcurrencyLimit = errors.New("the plan allows no more open workflows")
	// ErrRunInvalidRequest is returned for a request the store refuses before any
	// statement. Sending it again cannot succeed.
	ErrRunInvalidRequest = errors.New("the run request is malformed")
	// ErrRunWorkerCallNotAlone is returned when the worker calls a run function in a
	// transaction that already wrote or locked a row.
	ErrRunWorkerCallNotAlone = errors.New("the worker's run call does not run in a transaction of its own")
)

// WorkflowStage is one stage of a workflow request: the run component it executes and the
// executable snapshot the API resolved from the revision.
type WorkflowStage struct {
	Component string
	// ActiveDeadline bounds the program's execution (the Job's activeDeadlineSeconds), in
	// whole seconds.
	ActiveDeadline time.Duration
	Snapshot       []byte
}

// StartWorkflowRequest starts a workflow from the run definitions of one delivery revision.
// The caller resolved the plan's policy and the capacity before: a plan without an output
// deadline or an output retention never reaches the store.
type StartWorkflowRequest struct {
	TenantID       string
	EnvironmentUID string
	// OperationID identifies the request: the same ID and digest get the workflow already
	// started; the same ID with another digest is refused.
	OperationID   string
	RequestDigest string
	Revision      int64
	Stages        []WorkflowStage
	// OutputDeadline is how long a completed program has to confirm its output, counted
	// only while the cell reports and the API counts, in whole seconds.
	OutputDeadline time.Duration
	// OutputRetention is how long confirmed outputs are kept, in whole seconds.
	OutputRetention time.Duration
	CPUMillis       int64
	MemoryBytes     int64
	// MaxOpenWorkflows is the plan's limit on the tenant's open workflows.
	MaxOpenWorkflows int
}

// RetryRunRequest starts a new attempt of a stage that ended without success.
type RetryRunRequest struct {
	TenantID         string
	PreviousRunID    string
	OperationID      string
	RequestDigest    string
	CPUMillis        int64
	MemoryBytes      int64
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
	JobAbsent           bool
	StoppedAbsent       bool
	WinnerOutputID      string
}

// RunPod is one pod outcome in a cell's report.
type RunPod struct {
	UID     string
	Outcome PodOutcome
}

// RunCellReport is what the cell read from the WorkflowRun bound to a run.
type RunCellReport struct {
	CellID         string
	RunID          string
	WorkflowRunUID string
	// JobUID is the Job the WorkflowRun persisted; empty before it has one.
	JobUID       string
	JobCondition JobCondition
	// JobAbsent is true when the Job with JobUID is gone from the cell.
	JobAbsent bool
	Pods      []RunPod
	// StoppedAbsent is true when the WorkflowRun is stopped, no Job it released is at the
	// run's name and no pod of the run is running.
	StoppedAbsent bool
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
