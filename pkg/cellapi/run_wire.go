// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

// The routes of workflow runs (phase 6.1 of #1062; formal/runs/RunCommands.tla). The agent
// pulls the runs whose generation it has not acknowledged, writes each one (the WorkflowRun,
// or its stop), acknowledges the generation it wrote and reports what it observes; the cell's
// run gate asks, for each pod, whether it may run the program. Every write is idempotent, so
// the agent sends the same request again whenever its outcome is unknown, with no limit on
// the attempts.
const (
	RouteRunsDue = "POST /v1/cell/runs/due"
	// RouteRunsOpen lists the cell's runs that still hold their capacity: the agent reports
	// each one until it leaves the list, and ends its reconciliation of a run it does not
	// find there.
	RouteRunsOpen       = "POST /v1/cell/runs/open"
	RouteRunAcknowledge = "POST /v1/cell/runs/{id}/acknowledge"
	RouteRunReport      = "POST /v1/cell/runs/{id}/report"
	RouteRunAdmit       = "POST /v1/cell/runs/{id}/admit"
)

const (
	runsDuePath  = "/v1/cell/runs/due"
	runsOpenPath = "/v1/cell/runs/open"
)

func runPath(id, action string) string { return "/v1/cell/runs/" + id + "/" + action }

// The generations of a run's command: what the cell must hold.
const (
	// RunGenerationCreate asks for the run's WorkflowRun.
	RunGenerationCreate = 1
	// RunGenerationStop asks the cell to stop the run and hold it stopped.
	RunGenerationStop = 2
)

// MaxRunPods bounds the pods one RunReport names. A run has one pod but for the duplicates
// the Job controller may start; an agent with more reports them in several reports.
const MaxRunPods = 32

// The codes of the answers of the run routes, beside those of the commands:
//
//   - run_not_found: the run is not in the cell of the certificate. The agent drops it.
//   - run_integrity: the report or acknowledgement contradicts what the API recorded
//     (another WorkflowRun or Job UID, a condition or pod outcome that flipped). Sending it
//     again cannot succeed; the agent raises it and keeps observing the run, whose next
//     report may differ.
const (
	CodeRunNotFound  = "run_not_found"
	CodeRunIntegrity = "run_integrity"
)

// The outcomes of a run's report (ports.RunReportOutcome). A report ahead of its
// generation's acknowledgement leaves no state in the API: the agent reports its latest
// facts again until one is accepted (issue #1361). A stale one is older than a report the
// API took, and is dropped.
const (
	OutcomeRunAhead = "ahead"
	OutcomeRunStale = "stale"
)

// RunsDueRequest asks for up to Batch runs of the cell whose generation the agent has not
// acknowledged.
type RunsDueRequest struct {
	Batch int32 `json:"batch"`
}

// RunInput is the previous stage's confirmed output that a run reads.
type RunInput struct {
	ObjectKey     string `json:"object_key"`
	ObjectVersion string `json:"object_version"`
	// Digest is the hex SHA-256 of the object.
	Digest string `json:"digest"`
}

// RunCommand is a run the cell must write at Generation.
type RunCommand struct {
	RunID          string `json:"run_id"`
	TenantID       string `json:"tenant_id"`
	WorkflowID     string `json:"workflow_id"`
	Stage          int    `json:"stage"`
	Attempt        int    `json:"attempt"`
	EnvironmentUID string `json:"environment_uid"`
	Component      string `json:"component"`
	Generation     int    `json:"generation"`
	// ActiveDeadlineSeconds bounds the program's execution; the snapshot names the same.
	ActiveDeadlineSeconds int `json:"active_deadline_seconds"`
	// DeadlineSlotMillis is the slot of the clock the agent stamps its reports with.
	DeadlineSlotMillis int64 `json:"deadline_slot_ms"`
	// Snapshot is the stage's executable snapshot; SnapshotDigest is its hex SHA-256.
	Snapshot       []byte `json:"snapshot"`
	SnapshotDigest string `json:"snapshot_digest"`
	// Input is empty for a first stage.
	Input *RunInput `json:"input,omitempty"`
	// BoundJobUID is the Job UID the API bound to the run, sent with the stop only: once
	// the WorkflowRun is gone it is the agent's only live source of the UID. Empty when the
	// API bound none.
	BoundJobUID string `json:"bound_job_uid,omitempty"`
}

// RunsDueResponse is the runs one pull hands the cell.
type RunsDueResponse struct {
	Runs []RunCommand `json:"runs"`
}

// RunsOpenRequest asks for up to Batch open runs of the cell after AfterRunID, in run ID
// order; an empty AfterRunID starts from the first.
type RunsOpenRequest struct {
	AfterRunID string `json:"after_run_id,omitempty"`
	Batch      int32  `json:"batch"`
}

// OpenRun is a run of the cell that still holds its capacity.
type OpenRun struct {
	RunID           string `json:"run_id"`
	Generation      int    `json:"generation"`
	AckedGeneration int    `json:"acked_generation"`
	// BoundJobUID is the Job the API bound to the run; empty when it bound none.
	BoundJobUID string `json:"bound_job_uid,omitempty"`
	// DeadlineSlotMillis is the slot of the clock the agent stamps the run's reports with.
	DeadlineSlotMillis int64 `json:"deadline_slot_ms"`
}

// RunsOpenResponse is one page of the cell's open runs; fewer than the batch ends the list.
type RunsOpenResponse struct {
	Runs []OpenRun `json:"runs"`
}

// RunAcknowledgement says the agent wrote Generation of the run and read back the
// WorkflowRun with WorkflowRunUID; a stop written by the run's label once the WorkflowRun
// is gone carries no UID.
type RunAcknowledgement struct {
	Generation     int    `json:"generation"`
	WorkflowRunUID string `json:"workflow_run_uid,omitempty"`
}

// RunPod is the final phase of one pod of the run.
type RunPod struct {
	UID    string `json:"uid"`
	JobUID string `json:"job_uid"`
	// Outcome is succeeded, failed, or lost for a pod whose node was fenced before its
	// kubelet reported a final phase.
	Outcome string `json:"outcome"`
}

// The outcomes of a pod.
const (
	PodOutcomeSucceeded = "succeeded"
	PodOutcomeFailed    = "failed"
	PodOutcomeLost      = "lost"
)

// The terminal conditions of a run's Job.
const (
	JobConditionNone     = "none"
	JobConditionComplete = "complete"
	JobConditionFailed   = "failed"
)

// RunReport is what the cell observed of a run after it applied Generation
// (ports.RunCellReport). The agent reads the WorkflowRun first and the run's name after.
type RunReport struct {
	Generation int `json:"generation"`
	// ReportID is a new UUID for each report; StampSlot is the slot of the agent's clock,
	// in the run's DeadlineSlotMillis, the report was made in.
	ReportID        string   `json:"report_id"`
	StampSlot       int64    `json:"stamp_slot"`
	WorkflowRunUID  string   `json:"workflow_run_uid,omitempty"`
	PersistedJobUID string   `json:"persisted_job_uid,omitempty"`
	JobAtName       string   `json:"job_at_name,omitempty"`
	JobCondition    string   `json:"job_condition"`
	ConditionOf     string   `json:"condition_of,omitempty"`
	ConditionLost   bool     `json:"condition_lost"`
	Pods            []RunPod `json:"pods"`
}

// RunAdmission asks whether pod PodUID of Job JobUID may run the program. The cell's run
// gate sends it once it authenticated the pod.
type RunAdmission struct {
	JobUID string `json:"job_uid"`
	PodUID string `json:"pod_uid"`
}

// RunAdmissionResponse is the start gate's answer, recorded in the API before it is sent.
type RunAdmissionResponse struct {
	Admitted bool `json:"admitted"`
}
