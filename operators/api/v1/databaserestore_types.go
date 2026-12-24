// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DatabaseRestore asks for one customer database to be put back as it was at a past time
// (getloopscale/loop-runtime#271). loopdatabases creates it, in the namespace of the
// customer database clusters, when a customer asks for a restore; the platform operator
// runs it as a Job of `loop-runtime-ops restore database` and reports the outcome here.
// The service that creates it may create nothing else there: no pod, no exec.
//
// The spec never changes after creation: a different restore is a different object.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=dbr
// +kubebuilder:validation:XValidation:rule="self.spec == oldSelf.spec",message="spec is immutable; create another DatabaseRestore"
// +kubebuilder:printcolumn:name="Database",type=string,JSONPath=`.spec.database`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetTime`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=1"
type DatabaseRestore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DatabaseRestoreSpec   `json:"spec"`
	Status DatabaseRestoreStatus `json:"status,omitempty"`
}

// DatabaseRestoreSpec names the database and the moment to go back to.
type DatabaseRestoreSpec struct {
	// Cluster is the CloudNativePG cluster that holds the database, in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=50
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Cluster string `json:"cluster"`

	// Database is the customer database, db_<id>. The name reaches SQL, so nothing else
	// is accepted.
	// +kubebuilder:validation:Pattern=`^db_[a-z0-9]{1,40}$`
	Database string `json:"database"`

	// TargetTime is the moment the database goes back to.
	TargetTime metav1.Time `json:"targetTime"`
}

// DatabaseRestorePhase is where a restore stands.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type DatabaseRestorePhase string

const (
	// DatabaseRestorePending: not started; another restore of the same cluster may be
	// running, since a cluster recovers one temporary copy at a time.
	DatabaseRestorePending DatabaseRestorePhase = "Pending"
	// DatabaseRestoreRunning: its Job is recovering, copying or swapping.
	DatabaseRestoreRunning DatabaseRestorePhase = "Running"
	// DatabaseRestoreSucceeded: the database is as it was at the target time.
	DatabaseRestoreSucceeded DatabaseRestorePhase = "Succeeded"
	// DatabaseRestoreFailed: the restore did not happen; Reason says why.
	DatabaseRestoreFailed DatabaseRestorePhase = "Failed"
)

// Reasons a restore failed, for a caller to act on. Those a customer can fix come first.
const (
	// DatabaseRestoreReasonOutsideWindow: no backup reaches back to the target time, or
	// the time is not in the past. The customer can pick another time.
	DatabaseRestoreReasonOutsideWindow = "outside_window"
	// DatabaseRestoreReasonNoDatabase: the database did not exist at the target time, or
	// does not exist now.
	DatabaseRestoreReasonNoDatabase = "no_database"
	// DatabaseRestoreReasonInvalidDatabase: the name is not a customer database's.
	DatabaseRestoreReasonInvalidDatabase = "invalid_database"
	// DatabaseRestoreReasonInterruptedSwap: an earlier restore stopped between its two
	// renames; an operator has to decide which copy to keep (docs/runbooks.md).
	DatabaseRestoreReasonInterruptedSwap = "interrupted_swap"
	// DatabaseRestoreReasonFailed: anything else. The database is as it was unless
	// RolledBack is false and the message says otherwise.
	DatabaseRestoreReasonFailed = "failed"
)

// DatabaseRestoreStatus is what the operator observed.
type DatabaseRestoreStatus struct {
	// +optional
	Phase DatabaseRestorePhase `json:"phase,omitempty"`
	// Reason is set when the restore failed.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message says, for a person, what happened.
	// +optional
	Message string `json:"message,omitempty"`
	// JobName is the Job that runs the restore.
	// +optional
	JobName string `json:"jobName,omitempty"`
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// RecoveryTime is how long the temporary cluster took to reach the target time.
	// +optional
	RecoveryTime *metav1.Duration `json:"recoveryTime,omitempty"`
	// SwapTime is how long the database refused connections while the restored copy
	// took its name.
	// +optional
	SwapTime *metav1.Duration `json:"swapTime,omitempty"`
	// RolledBack is set when the swap failed and the database got its name back.
	// +optional
	RolledBack bool `json:"rolledBack,omitempty"`
}

// IsFinished reports whether the restore reached a phase it never leaves.
func (s DatabaseRestoreStatus) IsFinished() bool {
	return s.Phase == DatabaseRestoreSucceeded || s.Phase == DatabaseRestoreFailed
}

// DatabaseRestoreList contains a list of DatabaseRestore.
//
// +kubebuilder:object:root=true
type DatabaseRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseRestore `json:"items"`
}
