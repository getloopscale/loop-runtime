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

// CellEnvironmentFinalizer holds a CellEnvironment while its namespace goes away. The delivery
// policies resolve the parameter in the request's namespace and deny without it, the
// namespace controller included, so a parameter removed with the rest of the namespace leaves
// every delete after it refused and the namespace Terminating (#2030). The tenant controller
// writes every parameter with it; the cell operator's retirement removes it from a parameter
// being deleted once the proof of absence found nothing else in the namespace.
const CellEnvironmentFinalizer = "runtime.getloopscale.com/cell-environment"

// NamespaceRole is what an authorized namespace is for.
// +kubebuilder:validation:Enum=App;Run
type NamespaceRole string

const (
	// NamespaceRoleApp holds the environment's served workloads.
	NamespaceRoleApp NamespaceRole = "App"
	// NamespaceRoleRun holds the environment's one-off executions.
	NamespaceRoleRun NamespaceRole = "Run"
)

// EnvironmentIdentity names an environment by the IDs the platform's API gives it.
// Names can repeat across tenants and projects; these cannot. Tenant and project IDs
// are the API's own (tenant provisioning names tenants tn-...; projects are lower case
// DNS labels), and they go into label values, so they fit in 63 characters. Change the
// patterns together with the API's outbox (api/internal/db/store, validateDeliveryIdentity).
type EnvironmentIdentity struct {
	// +kubebuilder:validation:Pattern=`^tn-[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`
	TenantID string `json:"tenantID"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	ProjectID string `json:"projectID"`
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
	// DeletedAtRevision is the revision of the deletion in the delivery outbox. With
	// DeletedUpToEpoch it is the deletion's key.
	// +optional
	// +kubebuilder:validation:Minimum=1
	DeletedAtRevision int64 `json:"deletedAtRevision,omitempty"`
}

// Covers reports whether the tombstone deletes the environment at epoch.
func (t *EnvironmentTombstone) Covers(epoch int64) bool {
	return t != nil && t.DeletedUpToEpoch >= epoch
}

// Below reports whether the tombstone's key is older than (epoch, revision): no tombstone is
// below every key.
func (t *EnvironmentTombstone) Below(epoch, revision int64) bool {
	if t == nil {
		return true
	}
	return t.DeletedUpToEpoch < epoch || (t.DeletedUpToEpoch == epoch && t.DeletedAtRevision < revision)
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
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=4"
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
	// Namespaces are the namespaces the registration authorizes. A registration written only
	// to hold a deletion's tombstone, in a cell that never had the environment, names none, and
	// a registration that names none authorizes nothing.
	// +optional
	Namespaces []AuthorizedNamespace `json:"namespaces,omitempty"`
	// +optional
	Hosts            []string             `json:"hosts,omitempty"`
	ExecutionProfile ExecutionProfile     `json:"executionProfile"`
	Limits           EnvironmentLimits    `json:"limits"`
	References       AuthorizedReferences `json:"references"`
	// +optional
	Tombstone *EnvironmentTombstone `json:"tombstone,omitempty"`
	// RestoreGeneration is the restore generation of the API database that wrote this spec
	// (formal/delivery/RestoreCellFence.tla). A restore raises it on every object of the
	// cell before it reads the cell's evidence, and the admission policy refuses an UPDATE
	// that lowers it, so a command sent before the restore cannot land after the fence.
	// Absent reads as 1, the generation of an installation whose API database was never
	// restored.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RestoreGeneration int64 `json:"restoreGeneration,omitempty"`
}

// RestoreGenerationOf is the restore generation a spec field holds: an absent field (0)
// reads as 1, the generation of an API database never restored.
func RestoreGenerationOf(field int64) int64 {
	if field == 0 {
		return 1
	}
	return field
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
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=2"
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

// EnvironmentReleaseFinalizer is the cell operator's finalizer on every EnvironmentRelease.
// The delivery agent never sets or removes it.
const EnvironmentReleaseFinalizer = "runtime.getloopscale.com/environment-release"

// EnvironmentRelease is one revision of an environment that the delivery
// agent hands to the cell operator. The agent writes the spec; the operator
// writes the status and its finalizer.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Epoch",type=integer,JSONPath=`.spec.epoch`
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.schemaVersion) || (has(self.status) && has(self.status.schemaVersion))",message="status.schemaVersion stays once set: a writer that does not know it may not write or remove the status"
// +kubebuilder:metadata:annotations="runtime.getloopscale.com/schema-generation=7"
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
	// Snapshot is the revision's content as the cell gateway sent it: the canonical bytes
	// the API's delivery outbox holds, or their gzip, which the bytes name themselves
	// (cellapi.StoredSnapshotEncoding). The hex SHA-256 of the canonical bytes is the digest
	// the agent reads back and acknowledges. A release keeps one snapshot per revision: the
	// admission policy refuses a changed spec without a higher revision.
	// +kubebuilder:validation:MinLength=1
	Snapshot []byte `json:"snapshot"`
	// RestoreGeneration is the restore generation of the command that wrote this spec, or
	// of the restore's fence (see EnvironmentRegistrationSpec.RestoreGeneration). The
	// admission policy refuses an UPDATE that lowers it. Absent reads as 1.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RestoreGeneration int64 `json:"restoreGeneration,omitempty"`
}

// ReleasePhase is where the cell operator is with the revision of its intent. The
// phases follow the cell decision of the apply design (formal/delivery/ApplyDesign.tla,
// dec.phase): a revision is prepared beside the confirmed one, promoted, and either kept
// or compensated, or abandoned before any promotion.
// +kubebuilder:validation:Enum=Accepted;Preparing;Promoting;Compensating;Abandoned;Deleting
type ReleasePhase string

const (
	// ReleaseAccepted: the intent is on record and nothing of the revision is applied yet.
	ReleaseAccepted ReleasePhase = "Accepted"
	// ReleasePreparing: the revision's roots and objects are being created beside the
	// confirmed ones, out of public traffic.
	ReleasePreparing ReleasePhase = "Preparing"
	// ReleasePromoting: public traffic moves to the revision.
	ReleasePromoting ReleasePhase = "Promoting"
	// ReleaseCompensating: a failure after the promotion began; the confirmed set is being
	// restored.
	ReleaseCompensating ReleasePhase = "Compensating"
	// ReleaseAbandoned: the revision failed before its promotion and is being discarded.
	ReleaseAbandoned ReleasePhase = "Abandoned"
	// ReleaseDeleting: the release is being deleted.
	ReleaseDeleting ReleasePhase = "Deleting"
)

// ComponentState is the health of one component for one revision (§6.3 of the operator
// design): Ready, Progressing within its deadline, Stalled with a diagnosed cause, Unknown
// while the observation cannot decide, or Paused by a confirmed intent.
// +kubebuilder:validation:Enum=Ready;Progressing;Stalled;Unknown;Paused
type ComponentState string

const (
	ComponentReady       ComponentState = "Ready"
	ComponentProgressing ComponentState = "Progressing"
	ComponentStalled     ComponentState = "Stalled"
	ComponentUnknown     ComponentState = "Unknown"
	ComponentPaused      ComponentState = "Paused"
)

// Status bounds. The whole release, status and managedFields included, must stay under
// the 1.5 MiB the API server's etcd accepts per request, with the largest spec the
// dispatcher sends (768 KiB, §6.7), labels and annotations at MaxReleaseMetadataBytes, and
// every message and annotation made of characters JSON escapes to six bytes each. Only messages may hold such characters: names, roles and reasons have
// patterns.
const (
	// MaxReleaseConditions bounds status.conditions.
	MaxReleaseConditions = 20
	// MaxForeignConditions bounds the conditions of other writers, so the four the
	// operator owns (Ready, Reconciling, Stalled, RouteConverged) always fit.
	MaxForeignConditions = MaxReleaseConditions - 4
	// MaxStatusMessageLength bounds, in UTF-8 bytes, the message of a condition.
	MaxStatusMessageLength = 1024
	// MaxComponentMessageLength bounds, in UTF-8 bytes, the messages of a component and
	// of its pod diagnosis.
	MaxComponentMessageLength = 256
	// MaxReleaseComponents bounds status.components.
	MaxReleaseComponents = 64
	// MaxReleaseMetadataBytes bounds the labels and annotations of a release, keys and
	// values, in UTF-8 bytes. The schema cannot reach them: the release admission policy
	// (charts/loop-runtime-admission-policies, vap-cell-delivery.yaml) holds the same number.
	MaxReleaseMetadataBytes = 32 << 10
)

// ReleaseIntent is the revision the operator committed to apply. The operator writes it,
// and its finalizer, before the first effect of the revision.
type ReleaseIntent struct {
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
	// Generation is the metadata.generation of the spec the intent was taken from.
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`
	// SnapshotDigest is the hex SHA-256 of the canonical bytes of the spec's snapshot.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SnapshotDigest string `json:"snapshotDigest"`
}

// PodDiagnosis is why a pod of a component does not serve, as the CLI shows it: the
// container and the reason the kubelet gives (CrashLoopBackOff, ImagePullBackOff,
// OOMKilled, a failing probe).
type PodDiagnosis struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Pod string `json:"pod"`
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Container string `json:"container,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`
	Reason string `json:"reason"`
	// Message holds at most 256 UTF-8 bytes.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="size(bytes(self)) <= 256",message="a diagnosis message holds at most 256 bytes"
	Message string `json:"message,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	RestartCount int32 `json:"restartCount,omitempty"`
}

// ComponentStatus is the health of one component of the release, for the revision it
// names.
type ComponentStatus struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Role is the component's role in the revision (server-direct, worker-replicas, ...).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Role string `json:"role"`
	// Epoch, Revision and Generation name the intent this observation was made for. An
	// observation of another intent never certifies this one.
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
	// +kubebuilder:validation:Minimum=1
	Generation int64          `json:"generation"`
	State      ComponentState `json:"state"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`
	Reason string `json:"reason"`
	// Message holds at most 256 UTF-8 bytes.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="size(bytes(self)) <= 256",message="a component message holds at most 256 bytes"
	Message string `json:"message,omitempty"`
	// +optional
	Diagnosis *PodDiagnosis `json:"diagnosis,omitempty"`
}

// EnvironmentReleaseStatusSchemaVersion is the newest status schema this build of the
// operator knows: the set of status fields it reads and writes back without loss.
// Server-side apply removes every field its field manager wrote before and leaves out
// now, so an operator that does not know a field drops it, even inside the intent.
//
// Every status write of the operator carries status.schemaVersion: the lowest schema that
// knows every field the written status holds (releaseapply's status_schema_fields.json
// records the fields of each schema). The operator writes no status and starts no effect
// on a release whose schemaVersion is above its own. The CRD refuses a status write that
// removes schemaVersion, or the whole status, once it is set, so an operator built before
// schemaVersion existed cannot drop a field either.
//
// A status field is added in two releases, so the operator can always be rolled back one
// release:
//
//  1. Release K adds the field to EnvironmentReleaseStatus and to the CRD, raises this
//     version and records the new field set in status_schema_fields.json. It sets or
//     resets the field wherever it sets or resets the structure the field belongs to,
//     IntentOf included when the field is part of the intent, and writes no value of its
//     own otherwise. Its statuses require the previous schema, so the release before K
//     keeps operating on them.
//  2. Release K+1, cut after a published release shipped schema K, raises
//     EnvironmentReleaseStatusWritableSchemaVersion to K and writes the field.
//
// Rolling K+1 back to K keeps every field and K goes on operating, since K knows the
// field. Rolling back past K stops the delivery of each release whose status holds the
// field, without losing any of it: the operator reports a NewerStatusSchema event on the
// release and counts the refusal in
// loop_runtime_cell_operator_newer_status_schema_refusals_total. Roll forward to K.
//
// Other status writers own their conditions alone: they apply only their own conditions,
// under their own field manager, and never send schemaVersion or a field of the operator.
// The delivery agent also owns candidateOutcome, which the operator reads and never
// writes, so no rollback of the operator drops it.
// A writer that sent schemaVersion would share its ownership and keep it alive while an
// older operator drops the fields it does not know.
//
// The CRD must never go back either: an older schema prunes the fields it does not
// declare, schemaVersion included. The loop-runtime-crds release has a lifecycle of its
// own and keeps its CRDs on uninstall, but a rollback of that release would install the
// older schema; it is not supported.
const EnvironmentReleaseStatusSchemaVersion int64 = 2

// EnvironmentReleaseStatusWritableSchemaVersion is the newest status schema whose fields
// this build of the operator writes: the newest one a published release of the operator
// already knows, so the release one back keeps operating on every status this one writes.
// It is at most EnvironmentReleaseStatusSchemaVersion. The operator refuses, with no write,
// a status that requires a newer schema (releaseapply.ErrUnreleasedStatusSchema), whatever
// code built it. Schema 1 is the status an operator built before schemaVersion existed
// writes, so it is writable from the start.
const EnvironmentReleaseStatusWritableSchemaVersion int64 = 1

// EnvironmentReleaseStatus is the operator's report on a release.
//
// +kubebuilder:validation:XValidation:rule="!has(self.intent) || !has(self.observedRevision) || self.observedRevision <= self.intent.revision",message="observedRevision cannot pass the revision of the intent"
type EnvironmentReleaseStatus struct {
	// SchemaVersion is the lowest status schema that knows every field of the status, as
	// the operator that wrote it last computed it (see
	// EnvironmentReleaseStatusSchemaVersion).
	// +optional
	// +kubebuilder:validation:Minimum=1
	SchemaVersion int64 `json:"schemaVersion,omitempty"`
	// ObservedGeneration is the metadata.generation the status was computed from. Ready
	// holds only while it equals the release's generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ObservedRevision is the revision the status was computed for.
	// +optional
	ObservedRevision int64 `json:"observedRevision,omitempty"`
	// Intent is the revision the operator committed to apply.
	// +optional
	Intent *ReleaseIntent `json:"intent,omitempty"`
	// +optional
	Phase ReleasePhase `json:"phase,omitempty"`
	// Components is the health of each component for the revision of the intent.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Components []ComponentStatus `json:"components,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:XValidation:rule="self.all(c, size(bytes(c.message)) <= 1024)",message="a condition message holds at most 1024 bytes"
	// +kubebuilder:validation:XValidation:rule="self.filter(c, !(c.type in ['Ready', 'Reconciling', 'Stalled', 'RouteConverged'])).size() <= 16",message="other writers hold at most 16 conditions, so the operator's four always fit"
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// CandidateOutcome is how the API ended the operation of a revision the cell holds as
	// its candidate, as the delivery agent learned it from the API's cell gateway
	// (formal/delivery/ApplyDesign.tla Requery). Only the delivery agent writes it, under
	// its own field manager; the operator confirms or gives up its candidate on it and never
	// writes it.
	// +optional
	CandidateOutcome *CandidateOutcome `json:"candidateOutcome,omitempty"`
	// ConfirmedRevision is the revision the environment's roots record holds confirmed,
	// absent before the first confirmation. It and CandidateRevision restate that record (the ConfigMap barrier-<environment UID>), and never name a revision
	// before the record does. The pass that confirms or gives up the candidate writes them
	// right after the record, and a pass that finds them behind the record writes them before
	// anything else, so no effect a confirmation allowed goes out while they still name the
	// confirmed revision as the candidate. A read of the release that names revision R as the
	// candidate, with an older one confirmed, follows no effect the confirmation of R allowed.
	// The pass that prepares a candidate writes its objects before the status names it, and
	// names it at its end.
	//
	// They are projections: they count toward no status schema version, so this release
	// writes them while it writes schema 1 (EnvironmentReleaseStatusWritableSchemaVersion).
	// An operator that does not know them drops them on its next status write and loses
	// nothing, since the record holds them; the next operator that knows them writes them
	// again before any effect.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ConfirmedRevision int64 `json:"confirmedRevision,omitempty"`
	// CandidateRevision is the revision the environment's roots record holds as its
	// candidate, absent when it holds none. The operator writes it as it writes
	// ConfirmedRevision, in the same status write.
	// +optional
	// +kubebuilder:validation:Minimum=1
	CandidateRevision int64 `json:"candidateRevision,omitempty"`
}

// CandidateOutcome is the terminal outcome of the operation of one revision of the
// release's environment, under the epoch the release named it with.
type CandidateOutcome struct {
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`
	// +kubebuilder:validation:Minimum=1
	Revision int64 `json:"revision"`
	Outcome CandidateOutcomeValue `json:"outcome"`
}

// CandidateOutcomeValue is how an operation ended: activated (Succeeded), or ended without
// activating its revision.
// +kubebuilder:validation:Enum=Succeeded;Failed;Cancelled;Superseded
type CandidateOutcomeValue string

const (
	CandidateSucceeded  CandidateOutcomeValue = "Succeeded"
	CandidateFailed     CandidateOutcomeValue = "Failed"
	CandidateCancelled  CandidateOutcomeValue = "Cancelled"
	CandidateSuperseded CandidateOutcomeValue = "Superseded"
)

// EnvironmentReleaseList contains a list of EnvironmentRelease.
// +kubebuilder:object:root=true
type EnvironmentReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EnvironmentRelease `json:"items"`
}
