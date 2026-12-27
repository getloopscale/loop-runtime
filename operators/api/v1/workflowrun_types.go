// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A WorkflowRun is one single execution of a workflow stage in a cell (phase 6.1 of #1062;
// formal/runs/WorkflowRun.tla). The delivery agent writes it from the API's command, in the
// environment's Run namespace, and sets its stop; the cell operator owns the run's Job and
// writes the status. The resource lives apart from the environment's releases: no prune of a
// release reaches it or its Job.
//
// The operator creates the Job suspended, under the run's name, with the WorkflowRun as its
// controller owner, and persists the Job's UID in the status before it releases it (AdoptOnce):
// a Job at the name that another WorkflowRun owns, or that is not the persisted one, is never
// adopted or released. Once released, a Job that goes is never created again for the run.

// The names and labels of a run's objects.
const (
	// LabelRunID is the run's ID on its WorkflowRun, Job and pods.
	LabelRunID = "runtime.getloopscale.com/run-id"
	// RunJobFinalizer holds a run's Job until the API holds its terminal condition, or until
	// it has none (CollectKeepsCond): the Job may be the last place a Complete can be read.
	RunJobFinalizer = "runtime.getloopscale.com/run-condition"
	// RunPodFinalizer holds a run's pod until the API holds its final phase, so the phase
	// stays readable after the Job and the kubelet are done with the pod.
	RunPodFinalizer = "runtime.getloopscale.com/run-outcome"
	// RunFinalizer holds a WorkflowRun until the API released the run's reservation: the
	// agent ends its reconciliation of the run only then (JobOwnedByRun).
	RunFinalizer = "runtime.getloopscale.com/run-reservation"
	// AnnotationRunSnapshotDigest is the hex SHA-256 of the snapshot a run's Job was
	// rendered from.
	AnnotationRunSnapshotDigest = "runtime.getloopscale.com/run-snapshot-digest"
)

// RunObjectName is the name of a run's WorkflowRun and of its Job: deterministic in the run's
// ID, so a create whose answer was lost is found again by reading the name.
func RunObjectName(runID string) string { return "run-" + runID }

// WorkflowRunInput is the previous stage's confirmed output a run reads.
type WorkflowRunInput struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	ObjectKey string `json:"objectKey"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	ObjectVersion string `json:"objectVersion"`
	// Digest is the hex SHA-256 of the object.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Digest string `json:"digest"`
}

// WorkflowRunSpec is the run as the API's command names it. Everything but the stop is fixed
// at the create; the stop, once set, stays.
//
// +kubebuilder:validation:XValidation:rule="self.runID == oldSelf.runID && self.workflowID == oldSelf.workflowID && self.stage == oldSelf.stage && self.attempt == oldSelf.attempt && self.identity == oldSelf.identity && self.component == oldSelf.component && self.activeDeadlineSeconds == oldSelf.activeDeadlineSeconds && self.snapshot == oldSelf.snapshot && self.snapshotDigest == oldSelf.snapshotDigest && has(self.input) == has(oldSelf.input) && (!has(self.input) || self.input == oldSelf.input)",message="a WorkflowRun keeps the run it was created for; only its stop changes"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.stop) || !oldSelf.stop || (has(self.stop) && self.stop)",message="the stop of a WorkflowRun stays once set"
type WorkflowRunSpec struct {
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	RunID string `json:"runID"`
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	WorkflowID string `json:"workflowID"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	Stage int32 `json:"stage"`
	// +kubebuilder:validation:Minimum=1
	Attempt  int32               `json:"attempt"`
	Identity EnvironmentIdentity `json:"identity"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	Component string `json:"component"`
	// ActiveDeadlineSeconds bounds the program's execution: the Job's activeDeadlineSeconds.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	ActiveDeadlineSeconds int64 `json:"activeDeadlineSeconds"`
	// Snapshot is the stage's executable snapshot as the API holds it; SnapshotDigest is its
	// hex SHA-256.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Snapshot []byte `json:"snapshot"`
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SnapshotDigest string `json:"snapshotDigest"`
	// Input is empty for a first stage.
	// +optional
	Input *WorkflowRunInput `json:"input,omitempty"`
	// Stop asks the operator to stop the run: no Job is created or released, and the Job at
	// the run's name is deleted once its terminal condition, if it has one, is in the status.
	// +optional
	Stop bool `json:"stop,omitempty"`
}

// JobTerminalCondition is the terminal condition of a run's Job.
// +kubebuilder:validation:Enum=Complete;Failed
type JobTerminalCondition string

const (
	JobTerminalComplete JobTerminalCondition = "Complete"
	JobTerminalFailed   JobTerminalCondition = "Failed"
)

// WorkflowRunJobCondition is the terminal condition of the run's Job, copied before any
// deletion of the Job (M16): once the Job is gone, the status is where it is read.
type WorkflowRunJobCondition struct {
	Type JobTerminalCondition `json:"type"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	JobUID string `json:"jobUID"`
}

// WorkflowRunStatus is what the operator did with the run's Job. Each field is written once
// and never changes after.
//
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.jobUID) || (has(self.jobUID) && self.jobUID == oldSelf.jobUID)",message="the Job a WorkflowRun persisted stays its Job"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.released) || !oldSelf.released || (has(self.released) && self.released)",message="a released Job stays released"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.jobCondition) || (has(self.jobCondition) && self.jobCondition == oldSelf.jobCondition)",message="the Job's terminal condition stays once copied"
// +kubebuilder:validation:XValidation:rule="!has(self.released) || !self.released || has(self.jobUID)",message="only a persisted Job is released"
// +kubebuilder:validation:XValidation:rule="!has(self.jobCondition) || (has(self.jobUID) && self.jobCondition.jobUID == self.jobUID)",message="the condition copied is the persisted Job's"
type WorkflowRunStatus struct {
	// JobUID is the UID of the Job the operator created for the run and adopted.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	JobUID string `json:"jobUID,omitempty"`
	// Released is true once the operator let the Job run.
	// +optional
	Released bool `json:"released,omitempty"`
	// JobCondition is the Job's terminal condition.
	// +optional
	JobCondition *WorkflowRunJobCondition `json:"jobCondition,omitempty"`
}

// WorkflowRun is one execution of a workflow stage in the cell.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Stage",type=integer,JSONPath=`.spec.stage`
// +kubebuilder:printcolumn:name="Stop",type=boolean,JSONPath=`.spec.stop`
// +kubebuilder:printcolumn:name="Job",type=string,JSONPath=`.status.jobUID`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'run-' + self.spec.runID",message="a WorkflowRun is named run-<runID>"
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=1"
type WorkflowRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkflowRunSpec   `json:"spec"`
	Status WorkflowRunStatus `json:"status,omitempty"`
}

// WorkflowRunList is a list of WorkflowRuns.
//
// +kubebuilder:object:root=true
type WorkflowRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkflowRun `json:"items"`
}
