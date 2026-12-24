// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OwnershipUnit is the kind of unit an ownership root stands for (§3 of the operator
// design): what a revision's snapshot groups under one root.
// +kubebuilder:validation:Enum=component;workload;canary;routes;domain
type OwnershipUnit string

const (
	// OwnershipUnitComponent is the root of one component of the environment.
	OwnershipUnitComponent OwnershipUnit = "component"
	// OwnershipUnitWorkload is one instance of a component's workload, kept while revisions
	// share its workload digest.
	OwnershipUnitWorkload OwnershipUnit = "workload"
	// OwnershipUnitCanary is the temporary traffic split of a canary.
	OwnershipUnitCanary OwnershipUnit = "canary"
	// OwnershipUnitRoutes are the permanent routes of a component.
	OwnershipUnitRoutes OwnershipUnit = "routes"
	// OwnershipUnitDomain are the resources of one domain.
	OwnershipUnitDomain OwnershipUnit = "domain"
)

// OwnershipRoot is an object everything one unit of a revision runs hangs from by owner
// reference, in the environment's application namespace. It has no controller and no
// status: the cell operator creates it for a revision, records it in the environment's
// barrier record (operators/internal/roots), and deletes it in the foreground to retire it,
// so the garbage collector removes its dependents. Only the cell operator creates or deletes
// one, and its spec never changes: a unit whose content changes gets a new root.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Component",type=string,JSONPath=`.spec.component`
// +kubebuilder:printcolumn:name="Unit",type=string,JSONPath=`.spec.unit`
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=1"
type OwnershipRoot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec OwnershipRootSpec `json:"spec"`
}

// OwnershipRootSpec ties a root to the release it was created for and the unit it stands
// for, for the garbage collector's owner chain and for diagnosis.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the spec of an ownership root is immutable"
type OwnershipRootSpec struct {
	// ReleaseUID is the UID of the EnvironmentRelease the root was created for.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	ReleaseUID string `json:"releaseUID"`
	// Component is the name of the unit in the revision's snapshot.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Component string        `json:"component"`
	Unit      OwnershipUnit `json:"unit"`
	// Content is the digest of what the unit runs: hex SHA-256.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Content string `json:"content"`
	// Revision is the revision the root was created for.
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
}

// OwnershipRootList contains a list of OwnershipRoot.
// +kubebuilder:object:root=true
type OwnershipRootList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OwnershipRoot `json:"items"`
}
