// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReleaseSnapshotSlots are the names of the two ReleaseSnapshots of an environment, in its
// application namespace. One keeps the snapshot of the revision the core confirmed, the
// other the candidate's: both stay until the candidate's outcome is known
// (formal/delivery/ApplyDesign.tla, GPreserveBoth).
var ReleaseSnapshotSlots = []string{"release-snapshot-a", "release-snapshot-b"}

// ReleaseSnapshot is the cell operator's own copy of one revision's snapshot. The cell
// operator writes it, through the barrier, when it prepares the revision and before any
// object of the revision is written, from the release whose spec names that revision. The
// release's spec moves on to the next revision; the copy is what the operator restores the
// confirmed revision's objects from when a candidate is given up. Only the cell operator
// writes one, and it never writes the slot that holds the confirmed revision.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=1"
type ReleaseSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ReleaseSnapshotSpec `json:"spec"`
}

// ReleaseSnapshotSpec is one revision's snapshot, of one environment.
type ReleaseSnapshotSpec struct {
	// EnvironmentUID is the environment the snapshot is of.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	EnvironmentUID string `json:"environmentUID"`
	// Revision is the revision the snapshot is of.
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
	// Snapshot is the revision's snapshot, byte for byte as the release carried it, at most
	// 512 KiB (celldelivery.MaxSnapshotBytes). The base64 bound is the one the API server
	// counts the rule's cost by; it lets two more bytes through, which the rule refuses.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=699052
	// +kubebuilder:validation:XValidation:rule="size(self) <= 524288",message="a snapshot holds at most 512 KiB"
	Snapshot []byte `json:"snapshot"`
}

// ReleaseSnapshotList contains a list of ReleaseSnapshot.
// +kubebuilder:object:root=true
type ReleaseSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseSnapshot `json:"items"`
}
