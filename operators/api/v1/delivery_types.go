// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The delivery contract of a cell: who may write what about an environment.
//
// The tenant controller is the only writer of an EnvironmentRegistration, kept
// in the platform namespace, and of the CellEnvironment parameter it derives
// into each namespace the registration authorizes. The delivery agent writes
// EnvironmentRelease specs; the cell operator writes their status and its
// finalizer. A ValidatingAdmissionPolicy reads the CellEnvironment of the
// request's namespace and refuses any write that does not match it.

// CellEnvironmentParameterName is the name of the one CellEnvironment each
// authorized namespace holds. The admission binding resolves it by this name
// in the namespace of the request.
const CellEnvironmentParameterName = "environment"

// NamespaceRole is what an authorized namespace is for.
// +kubebuilder:validation:Enum=App;Run
type NamespaceRole string

const (
	// NamespaceRoleApp holds the environment's served workloads.
	NamespaceRoleApp NamespaceRole = "App"
	// NamespaceRoleRun holds the environment's one-off executions.
	NamespaceRoleRun NamespaceRole = "Run"
)

// EnvironmentIdentity names an environment by the platform's UUIDs. Names
// can repeat across tenants and projects; these cannot.
type EnvironmentIdentity struct {
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	TenantUID string `json:"tenantUID"`
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	ProjectUID string `json:"projectUID"`
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	EnvironmentUID string `json:"environmentUID"`
}

// AuthorizedNamespace is one namespace a registration authorizes, pinned to
// the UID it had when authorized, so a recreated namespace is a new one.
type AuthorizedNamespace struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	UID  string        `json:"uid"`
	Role NamespaceRole `json:"role"`
}

// EnvironmentTombstone records that an environment was deleted, so nothing
// at or below the epoch it names is applied again.
type EnvironmentTombstone struct {
	// DeletedUpToEpoch is the highest epoch the deletion covers.
	// +kubebuilder:validation:Minimum=1
	DeletedUpToEpoch int64 `json:"deletedUpToEpoch"`
}

// EnvironmentRegistration is the administrative record of an environment on
// a cell, written only by the tenant controller in the platform namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Epoch",type=integer,JSONPath=`.spec.epoch`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EnvironmentRegistration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec EnvironmentRegistrationSpec `json:"spec"`
}

// EnvironmentRegistrationSpec is what a cell authorizes for an environment.
type EnvironmentRegistrationSpec struct {
	Identity EnvironmentIdentity `json:"identity"`
	// +kubebuilder:validation:MinLength=1
	CellID string `json:"cellID"`
	// Epoch is the authorized epoch; only a new administrative command from
	// the API raises it.
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// +kubebuilder:validation:MinItems=1
	Namespaces []AuthorizedNamespace `json:"namespaces"`
	// +optional
	Hosts []string `json:"hosts,omitempty"`
	// +optional
	Tombstone *EnvironmentTombstone `json:"tombstone,omitempty"`
}

// EnvironmentRegistrationList contains a list of EnvironmentRegistration.
// +kubebuilder:object:root=true
type EnvironmentRegistrationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EnvironmentRegistration `json:"items"`
}

// CellEnvironment is the admission parameter of one authorized namespace,
// derived by the tenant controller from the EnvironmentRegistration.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Epoch",type=integer,JSONPath=`.spec.epoch`
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.role`
type CellEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CellEnvironmentSpec `json:"spec"`
}

// CellEnvironmentSpec is what the admission policy checks a write against.
type CellEnvironmentSpec struct {
	Identity EnvironmentIdentity `json:"identity"`
	// +kubebuilder:validation:MinLength=1
	CellID string `json:"cellID"`
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// NamespaceUID is the UID of the namespace this parameter authorizes.
	// +kubebuilder:validation:MinLength=1
	NamespaceUID string        `json:"namespaceUID"`
	Role         NamespaceRole `json:"role"`
	// +optional
	Hosts []string `json:"hosts,omitempty"`
}

// CellEnvironmentList contains a list of CellEnvironment.
// +kubebuilder:object:root=true
type CellEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CellEnvironment `json:"items"`
}

// EnvironmentRelease is one revision of an environment that the delivery
// agent hands to the cell operator. The agent writes the spec; the operator
// writes the status and its finalizer.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Epoch",type=integer,JSONPath=`.spec.epoch`
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
type EnvironmentRelease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EnvironmentReleaseSpec   `json:"spec"`
	Status EnvironmentReleaseStatus `json:"status,omitempty"`
}

// EnvironmentReleaseSpec names the environment, epoch and revision a release
// belongs to. Revisions only grow within an epoch.
type EnvironmentReleaseSpec struct {
	Identity EnvironmentIdentity `json:"identity"`
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
}

// EnvironmentReleaseStatus is the operator's report on a release.
type EnvironmentReleaseStatus struct {
	// +optional
	ObservedRevision int64 `json:"observedRevision,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EnvironmentReleaseList contains a list of EnvironmentRelease.
// +kubebuilder:object:root=true
type EnvironmentReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EnvironmentRelease `json:"items"`
}
