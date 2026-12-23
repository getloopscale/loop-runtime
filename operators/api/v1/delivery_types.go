// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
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

// ExecutionProfile is how the environment's pods run on the cell.
type ExecutionProfile struct {
	// ServiceAccountName is the ServiceAccount every pod of the environment
	// runs as.
	// +kubebuilder:validation:MinLength=1
	ServiceAccountName string `json:"serviceAccountName"`
	// PriorityClassName is the tenant PriorityClass of the environment's plan.
	// +kubebuilder:validation:MinLength=1
	PriorityClassName string `json:"priorityClassName"`
}

// EnvironmentLimits bounds what the environment's workloads may ask for.
type EnvironmentLimits struct {
	// MaxReplicas bounds the replicas of every workload and the maximum of
	// every scaler.
	// +kubebuilder:validation:Minimum=1
	MaxReplicas int32 `json:"maxReplicas"`
	// ContainerCPU bounds the CPU limit of each container.
	ContainerCPU resource.Quantity `json:"containerCPU"`
	// ContainerMemory bounds the memory limit of each container.
	ContainerMemory resource.Quantity `json:"containerMemory"`
	// ContainerEphemeralStorage bounds the ephemeral storage limit of each
	// container.
	ContainerEphemeralStorage resource.Quantity `json:"containerEphemeralStorage"`
}

// AuthorizedReferences names the objects outside a release that the
// environment's objects may reference.
type AuthorizedReferences struct {
	// Secrets are the Secrets of the namespace that pods may load and that
	// certificates and routes may name.
	// +optional
	// +listType=set
	Secrets []string `json:"secrets,omitempty"`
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
	Hosts            []string             `json:"hosts,omitempty"`
	ExecutionProfile ExecutionProfile     `json:"executionProfile"`
	Limits           EnvironmentLimits    `json:"limits"`
	References       AuthorizedReferences `json:"references"`
	// +optional
	Tombstone *EnvironmentTombstone `json:"tombstone,omitempty"`
}

var (
	// ErrNamespaceNotAuthorized is returned for a namespace the registration
	// does not list.
	ErrNamespaceNotAuthorized = errors.New("namespace is not authorized by the registration")
	// ErrEnvironmentDeleted is returned when the registration's tombstone
	// covers its epoch.
	ErrEnvironmentDeleted = errors.New("the registration's tombstone covers its epoch")
)

// ParameterFor derives the CellEnvironment the tenant controller writes into
// one namespace the registration authorizes: the registration's contract,
// pinned to that namespace's UID and role.
func (r *EnvironmentRegistration) ParameterFor(namespace string) (*CellEnvironment, error) {
	if t := r.Spec.Tombstone; t != nil && t.DeletedUpToEpoch >= r.Spec.Epoch {
		return nil, fmt.Errorf("registration %s/%s, epoch %d: %w", r.Namespace, r.Name, r.Spec.Epoch, ErrEnvironmentDeleted)
	}
	for _, ns := range r.Spec.Namespaces {
		if ns.Name != namespace {
			continue
		}
		return &CellEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: CellEnvironmentParameterName, Namespace: namespace},
			Spec: CellEnvironmentSpec{
				Identity:         r.Spec.Identity,
				CellID:           r.Spec.CellID,
				Epoch:            r.Spec.Epoch,
				NamespaceUID:     ns.UID,
				Role:             ns.Role,
				Hosts:            r.Spec.Hosts,
				ExecutionProfile: r.Spec.ExecutionProfile,
				Limits:           r.Spec.Limits,
				References:       r.Spec.References,
			},
		}, nil
	}
	return nil, fmt.Errorf("registration %s/%s, namespace %s: %w", r.Namespace, r.Name, namespace, ErrNamespaceNotAuthorized)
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
	Hosts            []string             `json:"hosts,omitempty"`
	ExecutionProfile ExecutionProfile     `json:"executionProfile"`
	Limits           EnvironmentLimits    `json:"limits"`
	References       AuthorizedReferences `json:"references"`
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
	// Snapshot is the revision's content as the API's delivery outbox holds it.
	// Its hex SHA-256 is the digest the agent reads back and acknowledges. A
	// release keeps one snapshot per revision: the admission policy refuses a
	// changed spec without a higher revision.
	// +kubebuilder:validation:MinLength=1
	Snapshot []byte `json:"snapshot"`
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

// EnvironmentStatusRecord counts the statuses the delivery agent reports for one
// environment in the cell, outside the EnvironmentRelease, so the count goes on
// when the release is deleted and created again (formal/delivery/StatusBinding.tla).
// One record per environment, named by the environment's UID, in the platform
// namespace. The agent reserves each sequence by an update conditional on the
// record's resourceVersion and UID; a record created again starts a new count,
// which the API binds by the record's UID. The agent creates and updates
// records and never deletes one.
//
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.environmentUID",message="a status record is named by its environmentUID"
// +kubebuilder:printcolumn:name="Environment",type=string,JSONPath=`.spec.environmentUID`
// +kubebuilder:printcolumn:name="Sequence",type=integer,JSONPath=`.spec.sequence`
type EnvironmentStatusRecord struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec EnvironmentStatusRecordSpec `json:"spec"`
}

// EnvironmentStatusRecordSpec is the environment a record counts for and the last
// sequence reserved.
//
// +kubebuilder:validation:XValidation:rule="self.environmentUID == oldSelf.environmentUID && self.cellID == oldSelf.cellID",message="environmentUID and cellID are immutable"
// +kubebuilder:validation:XValidation:rule="self.sequence >= oldSelf.sequence",message="sequence never goes back"
type EnvironmentStatusRecordSpec struct {
	// +kubebuilder:validation:MinLength=1
	EnvironmentUID string `json:"environmentUID"`
	// +kubebuilder:validation:MinLength=1
	CellID string `json:"cellID"`
	// Sequence is the last status sequence reserved under this record.
	// +kubebuilder:validation:Minimum=1
	Sequence int64 `json:"sequence"`
}

// EnvironmentStatusRecordList contains a list of EnvironmentStatusRecord.
// +kubebuilder:object:root=true
type EnvironmentStatusRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EnvironmentStatusRecord `json:"items"`
}
