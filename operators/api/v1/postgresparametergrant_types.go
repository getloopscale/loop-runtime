// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PostgresParameterGrant keeps one role of a CloudNativePG cluster allowed to SET one
// parameter (GRANT SET ON PARAMETER). CloudNativePG declares roles and databases but no
// parameter privilege, and postInitSQL runs once, on a new cluster, before its managed roles
// exist. The platform operator checks the grant on a schedule, as a Job of `loop-runtime-ops
// grant parameter` under the cluster's exec account, and grants it again when it is missing,
// so a manual REVOKE does not last.
//
// The chart of the cluster (infra/helm/platform-postgres, parameterGrants) creates one per
// grant, in the namespace of the cluster.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=pgpgrant
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.cluster`
// +kubebuilder:printcolumn:name="Parameter",type=string,JSONPath=`.spec.parameter`
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.role`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Checked",type=date,JSONPath=`.status.lastCheckedAt`
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=1"
type PostgresParameterGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PostgresParameterGrantSpec   `json:"spec"`
	Status PostgresParameterGrantStatus `json:"status,omitempty"`
}

// PostgresParameterGrantSpec names the cluster, the parameter and the role. The names reach
// SQL, so only plain lower-case identifiers are accepted.
type PostgresParameterGrantSpec struct {
	// Cluster is the CloudNativePG cluster, in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=50
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Cluster string `json:"cluster"`

	// Parameter is the configuration parameter, such as loopscale.read_only_reason.
	// +kubebuilder:validation:MaxLength=127
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?$`
	Parameter string `json:"parameter"`

	// Role is the role that may SET the parameter.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]*$`
	Role string `json:"role"`
}

// Reasons of the Ready condition.
const (
	// PostgresParameterGrantReasonGranted: the role holds the privilege; the last check found
	// it, or granted it.
	PostgresParameterGrantReasonGranted = "Granted"
	// PostgresParameterGrantReasonRoleMissing: the cluster has no such role yet. CloudNativePG
	// creates managed roles after the cluster starts, so this clears by itself.
	PostgresParameterGrantReasonRoleMissing = "RoleMissing"
	// PostgresParameterGrantReasonFailed: the check could not run or the GRANT failed.
	PostgresParameterGrantReasonFailed = "Failed"
	// PostgresParameterGrantReasonChecking: no check has finished since the spec changed.
	PostgresParameterGrantReasonChecking = "Checking"
)

// Results `loop-runtime-ops grant parameter` writes (cmd/loop-runtime-ops/grant_subcmd.go).
const (
	// PostgresParameterGrantResultPresent: the role already held the privilege.
	PostgresParameterGrantResultPresent = "present"
	// PostgresParameterGrantResultGranted: the privilege was missing and is now granted.
	PostgresParameterGrantResultGranted = "granted"
	// PostgresParameterGrantResultRoleMissing: the role does not exist.
	PostgresParameterGrantResultRoleMissing = "role_missing"
	// PostgresParameterGrantResultFailed: anything else.
	PostgresParameterGrantResultFailed = "failed"
)

// PostgresParameterGrantStatus is what the last check found.
type PostgresParameterGrantStatus struct {
	// ObservedGeneration is the generation of the spec the last finished check ran for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions holds Ready: True when the role holds the privilege.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// JobName is the newest Job that checked the grant, running or finished.
	// +optional
	JobName string `json:"jobName,omitempty"`
	// CheckedJobName is the Job whose result the status shows. A JobName that differs is a
	// check still running, or one whose result the operator has not read yet.
	// +optional
	CheckedJobName string `json:"checkedJobName,omitempty"`
	// LastCheckedAt is when the operator read the result of the last check.
	// +optional
	LastCheckedAt *metav1.Time `json:"lastCheckedAt,omitempty"`
	// LastCorrectedAt is the last time a check found the privilege missing and granted it.
	// +optional
	LastCorrectedAt *metav1.Time `json:"lastCorrectedAt,omitempty"`
}

// PostgresParameterGrantList contains a list of PostgresParameterGrant.
//
// +kubebuilder:object:root=true
type PostgresParameterGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PostgresParameterGrant `json:"items"`
}
