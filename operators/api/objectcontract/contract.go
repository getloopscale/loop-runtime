// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package objectcontract is the type matrix of the cell: what the API serves for each kind
// and what the cell operator does with an object of that kind, by producer, modality and
// stage. The renderer (api module) and the cell operator (operators module) both import it,
// so the two sides of the contract cannot drift.
package objectcontract

import (
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The type matrix has two parts. kindRegistry says what the API serves for a
// kind: its REST resource, versions and the component that serves it.
// objectContracts says what the cell operator does with an object of that kind,
// which depends on who produced it: the same kind can be rendered by the
// platform or derived by a controller (an HPA the renderer emits, or one KEDA
// creates for a ScaledObject), and the two are handled differently.

// KindInfo is the API registration of a kind.
type KindInfo struct {
	Group    string
	Kind     string
	Resource string // the plural REST resource
	// Version is the API version the platform writes.
	Version string
	// ServedVersions are the versions the installed API serves for the kind;
	// a document at any of them names the same REST object.
	ServedVersions []string
	Namespaced     bool
	// Component is the installed software that serves the kind, at the
	// version the platform installs (Observed on the staging cell-0 cluster,
	// Kubernetes v1.34.11, on 2026-12-21).
	Component string
	// ReportsObservedGeneration: the kind's status, or its Ready condition,
	// carries the generation its controller last processed. A health rule
	// may compare generations only for these kinds.
	ReportsObservedGeneration bool
}

const (
	componentKubernetes  = "kubernetes v1.34.11"
	componentRollouts    = "argo-rollouts v1.7.2"
	componentKEDA        = "keda 2.16.1"
	componentKEDAHTTP    = "keda-add-ons-http 0.8.0"
	componentTraefik     = "traefik v3.8.2"
	componentCertManager = "cert-manager v1.21.4"
	componentESO         = "external-secrets v0.18.2"
)

var kindRegistry = []KindInfo{
	{Group: "apps", Kind: "Deployment", Resource: "deployments", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes, ReportsObservedGeneration: true},
	{Group: "argoproj.io", Kind: "Rollout", Resource: "rollouts", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentRollouts, ReportsObservedGeneration: true},
	{Group: "", Kind: "Service", Resource: "services", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	// KEDA 2.16.1 ScaledObject and keda-add-ons-http 0.8.0 HTTPScaledObject
	// conditions carry no observedGeneration (apis/keda/v1alpha1/condition_types.go,
	// config/crd/bases/http.keda.sh_httpscaledobjects.yaml).
	{Group: "keda.sh", Kind: "ScaledObject", Resource: "scaledobjects", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentKEDA},
	{Group: "http.keda.sh", Kind: "HTTPScaledObject", Resource: "httpscaledobjects", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentKEDAHTTP},
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler", Resource: "horizontalpodautoscalers", Version: "v2", ServedVersions: []string{"v2", "v1"}, Namespaced: true, Component: componentKubernetes, ReportsObservedGeneration: true},
	{Group: "traefik.io", Kind: "IngressRoute", Resource: "ingressroutes", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentTraefik},
	{Group: "traefik.io", Kind: "Middleware", Resource: "middlewares", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentTraefik},
	{Group: "traefik.io", Kind: "TraefikService", Resource: "traefikservices", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentTraefik},
	{Group: "cert-manager.io", Kind: "Certificate", Resource: "certificates", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentCertManager, ReportsObservedGeneration: true},
	{Group: "argoproj.io", Kind: "AnalysisTemplate", Resource: "analysistemplates", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentRollouts},
	{Group: "policy", Kind: "PodDisruptionBudget", Resource: "poddisruptionbudgets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes, ReportsObservedGeneration: true},
	{Group: "batch", Kind: "Job", Resource: "jobs", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	{Group: "networking.k8s.io", Kind: "NetworkPolicy", Resource: "networkpolicies", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	{Group: "external-secrets.io", Kind: "ExternalSecret", Resource: "externalsecrets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentESO},
	{Group: "", Kind: "ConfigMap", Resource: "configmaps", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	{Group: "apps", Kind: "ReplicaSet", Resource: "replicasets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes, ReportsObservedGeneration: true},
	{Group: "", Kind: "Pod", Resource: "pods", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	{Group: "", Kind: "Secret", Resource: "secrets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentKubernetes},
	{Group: "argoproj.io", Kind: "AnalysisRun", Resource: "analysisruns", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true, Component: componentRollouts},
	{Group: "cert-manager.io", Kind: "CertificateRequest", Resource: "certificaterequests", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true, Component: componentCertManager, ReportsObservedGeneration: true},
}

// KindFor returns the registration of a kind.
func KindFor(gk schema.GroupKind) (KindInfo, bool) {
	for _, k := range kindRegistry {
		if k.Group == gk.Group && k.Kind == gk.Kind {
			return k, true
		}
	}
	return KindInfo{}, false
}

// Producer is who creates an object in a tenant namespace.
type Producer string

const (
	ProducerRenderer              Producer = "renderer"
	ProducerEnvironmentController Producer = "environment-controller" // NetworkPolicies and ConfigMaps of a namespace
	ProducerSecretSync            Producer = "secret-sync"            // ExternalSecrets of an environment
	ProducerKubernetes            Producer = "kubernetes"             // in-tree controllers: ReplicaSets of a Deployment, Pods
	ProducerRollouts              Producer = "argo-rollouts"
	ProducerKEDA                  Producer = "keda"
	ProducerKEDAHTTP              Producer = "keda-http-add-on"
	ProducerCertManager           Producer = "cert-manager"
	ProducerExternalSecrets       Producer = "external-secrets"
)

// ObjectOrigin says who writes, checks and cleans up an object.
type ObjectOrigin string

const (
	// OriginRenderer: the renderer emits it and the cell operator applies,
	// checks and deletes it.
	OriginRenderer ObjectOrigin = "renderer"
	// OriginPlatformController: a trusted platform controller writes it (the
	// environment controller, the secret sync); the cell operator only reads it.
	OriginPlatformController ObjectOrigin = "platform-controller"
	// OriginDerived: a controller derives it from another object; the cell
	// operator never writes it.
	OriginDerived ObjectOrigin = "derived"
)

// ApplyPolicy is how the cell operator writes an object.
type ApplyPolicy string

const (
	// ApplyServerSide: server-side apply with the operator's field manager,
	// leaving out every field FieldsExcludedFromApply names.
	ApplyServerSide ApplyPolicy = "server-side-apply"
	// ApplyCreateOnly: a deterministic CREATE; later writes touch only the
	// fields the protocol names (a run's Job: suspension and cancellation).
	ApplyCreateOnly ApplyPolicy = "create-only"
	// ApplyNone: the operator never writes it.
	ApplyNone ApplyPolicy = "none"
)

// Modality is a way an app runs that changes who owns a field.
type Modality string

const (
	// ModalityAlways: the ownership holds in every modality.
	ModalityAlways Modality = "always"
	// ScalingManual: the release declares the replica count.
	ScalingManual Modality = "scaling-manual"
	// ScalingAutoscaled: an HPA or KEDA scales the workload.
	ScalingAutoscaled Modality = "scaling-autoscaled"
	// ScalingHandoff: the replica count passes between the release and an
	// autoscaler (plan B7).
	ScalingHandoff Modality = "scaling-handoff"
	// DeliveryDirect: the workload rolls out without a canary.
	DeliveryDirect Modality = "delivery-direct"
	// DeliveryCanary: Argo Rollouts shifts traffic between a stable and a
	// canary Service.
	DeliveryCanary Modality = "delivery-canary"
)

// FieldWrite is when the cell operator writes a field.
type FieldWrite string

const (
	// WriteEveryApply: the field is in every server-side apply of the
	// operator's field manager.
	WriteEveryApply FieldWrite = "every-apply"
	// WriteOnCreate: the operator sets the whole field in the CREATE and
	// leaves it out of every later apply; Manager owns it afterwards.
	WriteOnCreate FieldWrite = "on-create"
	// WriteHandoff: the temporary manager applies the current value once to
	// share ownership during a transfer, then stops (plan B7).
	WriteHandoff FieldWrite = "handoff"
	// WriteNever: the operator never writes the field.
	WriteNever FieldWrite = "never"
)

// Field managers of the cell operator.
const (
	ManagerCellOperator = "loop-cell-operator"
	// ManagerCellOperatorCreate writes the CREATE, the WriteOnCreate fields included. It is
	// not ManagerCellOperator: managed fields key an entry by manager and operation, and the
	// operator's own server-side apply would conflict with an Update entry of the same name.
	// After the CREATE it keeps only the WriteOnCreate fields, until their owner takes them.
	ManagerCellOperatorCreate = "loop-cell-operator-create"
	ManagerScaleHandoff       = "loop-scale-handoff"
)

const (
	ownerAutoscaler      = "the workload's autoscaler (HPA or KEDA)"
	ownerRolloutsTraffic = "argo-rollouts traffic routing"
	ownerRolloutsService = "argo-rollouts service selector"
	ownerJobController   = "the Job controller"
)

// FieldOwnership is who owns one field, in one modality.
type FieldOwnership struct {
	Path string
	// Atomic: the API merges the field as one value (a map or list with
	// atomic strategy). One manager owns all of it; no other manager can own
	// an entry inside it.
	Atomic  bool
	When    Modality
	Manager string
	Write   FieldWrite
}

// HealthRule names the check that makes an object healthy.
type HealthRule string

const (
	HealthRolloutHealthy        HealthRule = "rollout-healthy"
	HealthDeploymentAvailable   HealthRule = "deployment-available"
	HealthExists                HealthRule = "exists"
	HealthScaledObjectReady     HealthRule = "scaledobject-ready"
	HealthHTTPScaledObjectReady HealthRule = "httpscaledobject-ready"
	HealthCertificateReady      HealthRule = "certificate-ready"
	HealthJobTerminal           HealthRule = "job-terminal"
	HealthNotChecked            HealthRule = "not-checked"
)

// HealthEvidence is one observation a health rule requires.
type HealthEvidence string

const (
	// EvidenceObservedGeneration: the controller reports it processed the
	// object's current metadata.generation.
	EvidenceObservedGeneration HealthEvidence = "observed-generation"
	EvidenceRolloutPhase       HealthEvidence = "rollout-phase-healthy"
	EvidenceUpdatedAvailable   HealthEvidence = "updated-replicas-available"
	EvidenceContentApplied     HealthEvidence = "content-applied" // the object holds what the operator applied
	EvidenceReadyCondition     HealthEvidence = "ready-condition-true"
	EvidenceNoScalerError      HealthEvidence = "no-scaler-error"
	// EvidenceTargetMatchesSpec: the scaler's resolved target (KEDA
	// status.scaleTargetGVKR, the add-on's scaleTargetRef) is the applied one.
	EvidenceTargetMatchesSpec HealthEvidence = "target-matches-spec"
	// EvidenceAppliedSpecMatches: the scaler object holds the spec the
	// operator applied (read back, compared field by field).
	EvidenceAppliedSpecMatches HealthEvidence = "applied-spec-matches"
	// EvidenceHPAProjectionMatches: the HPA KEDA derives (status.hpaName)
	// matches ProjectScaledObject of the applied spec. The projection loses
	// information (a minimum of zero becomes one, a cron trigger's
	// desiredReplicas never reaches the HPA), so this proves the bounds and
	// metrics, not that KEDA processed every field.
	EvidenceHPAProjectionMatches HealthEvidence = "hpa-projection-matches"
	// EvidenceAddOnScaledObjectMatches: the ScaledObject the HTTP add-on
	// derives targets the applied workload with the applied bounds.
	EvidenceAddOnScaledObjectMatches HealthEvidence = "add-on-scaledobject-matches"
	// EvidenceActivityMatchesSource: zero replicas only while the trigger is
	// inactive; when active, ready pods at the desired scale (plan B28).
	EvidenceActivityMatchesSource HealthEvidence = "activity-matches-source"
	// EvidenceInterceptorRoutesHosts: the interceptor's routing table serves
	// every host of the HTTPScaledObject (plan B28).
	EvidenceInterceptorRoutesHosts HealthEvidence = "interceptor-routes-hosts"
	// EvidenceFunctionalRequest: a request through the external hostname
	// reached this workload, recorded by workloadDigest and routeDigest (plan B28).
	EvidenceFunctionalRequest HealthEvidence = "functional-request"
	EvidenceCertificateHosts  HealthEvidence = "certificate-covers-hosts"
	EvidenceJobTerminal       HealthEvidence = "job-complete-or-failed"
)

var healthEvidence = map[HealthRule][]HealthEvidence{
	HealthRolloutHealthy:      {EvidenceObservedGeneration, EvidenceRolloutPhase},
	HealthDeploymentAvailable: {EvidenceObservedGeneration, EvidenceUpdatedAvailable},
	HealthExists:              {EvidenceContentApplied},
	// No scaler reports observedGeneration, and the derived objects lose
	// information, so each piece of the configuration is checked where it
	// lands: the applied spec on the object, the bounds and metrics on the
	// derived HPA or ScaledObject, and the triggers through the activity.
	HealthScaledObjectReady: {EvidenceReadyCondition, EvidenceNoScalerError, EvidenceAppliedSpecMatches, EvidenceTargetMatchesSpec,
		EvidenceHPAProjectionMatches, EvidenceActivityMatchesSource},
	HealthHTTPScaledObjectReady: {EvidenceReadyCondition, EvidenceAppliedSpecMatches, EvidenceTargetMatchesSpec,
		EvidenceAddOnScaledObjectMatches, EvidenceInterceptorRoutesHosts, EvidenceFunctionalRequest},
	HealthCertificateReady: {EvidenceObservedGeneration, EvidenceReadyCondition, EvidenceCertificateHosts},
	HealthJobTerminal:      {EvidenceJobTerminal},
	HealthNotChecked:       nil,
}

// HealthEvidenceFor returns what a health rule requires.
func HealthEvidenceFor(rule HealthRule) []HealthEvidence {
	return slices.Clone(healthEvidence[rule])
}

// DeletionRule names how an object goes away.
type DeletionRule string

const (
	DeleteBackground       DeletionRule = "background"         // DELETE with background propagation, then confirm absence
	DeleteForegroundNoPods DeletionRule = "foreground-no-pods" // foreground propagation, owner checked, no pod left
	DeleteByOwner          DeletionRule = "by-owner"           // garbage collected through its controller owner reference
	// DeleteAfterCertificate: the operator deletes the Secret a Certificate
	// names in spec.secretName after the Certificate is gone. cert-manager
	// v1.21.4 sets no owner reference on it by default
	// (enableCertificateOwnerRef: false) and the cell install keeps the default.
	DeleteAfterCertificate DeletionRule = "after-certificate"
	DeleteNever            DeletionRule = "never" // the operator never deletes it
)

// ObjectContract is what the cell operator does with an object of one kind
// from one producer.
type ObjectContract struct {
	Group    string
	Kind     string
	Producer Producer
	Origin   ObjectOrigin
	Apply    ApplyPolicy
	// Fields lists the fields whose owner depends on the modality, or that
	// another manager owns.
	Fields   []FieldOwnership
	Health   HealthRule
	Deletion DeletionRule
	// RecreateOnImmutableChange allows a delete and create when an apply is
	// refused for an immutable field.
	RecreateOnImmutableChange bool
}

// FieldsExcludedFromApply returns the fields the operator leaves out of its
// recurring server-side apply in the given modalities.
func (c ObjectContract) FieldsExcludedFromApply(modalities ...Modality) []string {
	var out []string
	for _, f := range c.Fields {
		if f.When != ModalityAlways && !slices.Contains(modalities, f.When) {
			continue
		}
		if f.Write != WriteEveryApply && !slices.Contains(out, f.Path) {
			out = append(out, f.Path)
		}
	}
	return out
}

// replicaOwnership is who owns a workload's spec.replicas (plan B7): the
// operator under manual scaling, the autoscaler under autoscaling, and the
// temporary manager while the count passes from one to the other.
var replicaOwnership = []FieldOwnership{
	{Path: "spec.replicas", When: ScalingManual, Manager: ManagerCellOperator, Write: WriteEveryApply},
	{Path: "spec.replicas", When: ScalingAutoscaled, Manager: ownerAutoscaler, Write: WriteNever},
	{Path: "spec.replicas", When: ScalingHandoff, Manager: ManagerScaleHandoff, Write: WriteHandoff},
}

var objectContracts = []ObjectContract{
	{Group: "apps", Kind: "Deployment", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Fields: replicaOwnership,
		Health: HealthDeploymentAvailable, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "argoproj.io", Kind: "Rollout", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Fields: replicaOwnership,
		Health: HealthRolloutHealthy, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "", Kind: "Service", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		// Kubernetes 1.34 merges spec.selector as one map. Under a canary the
		// operator writes the whole selector at CREATE and Rollouts owns it
		// afterwards, because it adds rollouts-pod-template-hash to it.
		Fields: []FieldOwnership{
			{Path: "spec.selector", Atomic: true, When: DeliveryDirect, Manager: ManagerCellOperator, Write: WriteEveryApply},
			{Path: "spec.selector", Atomic: true, When: DeliveryCanary, Manager: ownerRolloutsService, Write: WriteOnCreate},
		},
		Health: HealthExists, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "keda.sh", Kind: "ScaledObject", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthScaledObjectReady, Deletion: DeleteBackground},
	{Group: "http.keda.sh", Kind: "HTTPScaledObject", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthHTTPScaledObjectReady, Deletion: DeleteBackground},
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "IngressRoute", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "Middleware", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "TraefikService", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		// The Traefik CRD merges spec.weighted.services as one list. The
		// operator creates it at 100/0 and Rollouts owns the weights after.
		Fields: []FieldOwnership{
			{Path: "spec.weighted.services", Atomic: true, When: DeliveryCanary, Manager: ownerRolloutsTraffic, Write: WriteOnCreate},
		},
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "cert-manager.io", Kind: "Certificate", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthCertificateReady, Deletion: DeleteBackground},
	{Group: "argoproj.io", Kind: "AnalysisTemplate", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "policy", Kind: "PodDisruptionBudget", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "batch", Kind: "Job", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyCreateOnly,
		Fields: []FieldOwnership{{Path: "status", When: ModalityAlways, Manager: ownerJobController, Write: WriteNever}},
		Health: HealthJobTerminal, Deletion: DeleteForegroundNoPods},

	{Group: "networking.k8s.io", Kind: "NetworkPolicy", Producer: ProducerEnvironmentController, Origin: OriginPlatformController, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},
	{Group: "external-secrets.io", Kind: "ExternalSecret", Producer: ProducerSecretSync, Origin: OriginPlatformController, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},
	{Group: "", Kind: "ConfigMap", Producer: ProducerEnvironmentController, Origin: OriginPlatformController, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},

	// Derived by controllers from other objects. The operator never writes
	// them; it resolves their producer from a verified controller owner
	// reference (ResolveProducer).
	{Group: "apps", Kind: "ReplicaSet", Producer: ProducerKubernetes, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "apps", Kind: "ReplicaSet", Producer: ProducerRollouts, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "", Kind: "Pod", Producer: ProducerKubernetes, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "argoproj.io", Kind: "AnalysisRun", Producer: ProducerRollouts, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	// KEDA 2.16.1 creates the HPA of a ScaledObject with a controller
	// reference to it (controllers/keda/hpa.go).
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler", Producer: ProducerKEDA, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	// keda-add-ons-http 0.8.0 creates the ScaledObject of an HTTPScaledObject
	// with a controller reference to it (operator/controllers/http/scaled_object.go).
	{Group: "keda.sh", Kind: "ScaledObject", Producer: ProducerKEDAHTTP, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	// The secret sync writes ExternalSecrets with creationPolicy: Owner
	// (api/internal/k8s/secretsync/secret_k8s_manager.go).
	{Group: "", Kind: "Secret", Producer: ProducerExternalSecrets, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "", Kind: "Secret", Producer: ProducerCertManager, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteAfterCertificate},
	{Group: "cert-manager.io", Kind: "CertificateRequest", Producer: ProducerCertManager, Origin: OriginDerived, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
}

// ContractFor returns what the operator does with a kind from a producer.
func ContractFor(gk schema.GroupKind, producer Producer) (ObjectContract, bool) {
	for _, c := range objectContracts {
		if c.Group == gk.Group && c.Kind == gk.Kind && c.Producer == producer {
			return c, true
		}
	}
	return ObjectContract{}, false
}

// derivation is a producer a controller owner reference proves.
type derivation struct {
	owner, child schema.GroupKind
	producer     Producer
}

var derivations = []derivation{
	{owner: schema.GroupKind{Group: "apps", Kind: "Deployment"}, child: schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}, producer: ProducerKubernetes},
	{owner: schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"}, child: schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}, producer: ProducerRollouts},
	{owner: schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"}, child: schema.GroupKind{Group: "argoproj.io", Kind: "AnalysisRun"}, producer: ProducerRollouts},
	{owner: schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}, child: schema.GroupKind{Kind: "Pod"}, producer: ProducerKubernetes},
	{owner: schema.GroupKind{Group: "batch", Kind: "Job"}, child: schema.GroupKind{Kind: "Pod"}, producer: ProducerKubernetes},
	{owner: schema.GroupKind{Group: "keda.sh", Kind: "ScaledObject"}, child: schema.GroupKind{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}, producer: ProducerKEDA},
	{owner: schema.GroupKind{Group: "http.keda.sh", Kind: "HTTPScaledObject"}, child: schema.GroupKind{Group: "keda.sh", Kind: "ScaledObject"}, producer: ProducerKEDAHTTP},
	{owner: schema.GroupKind{Group: "external-secrets.io", Kind: "ExternalSecret"}, child: schema.GroupKind{Kind: "Secret"}, producer: ProducerExternalSecrets},
	{owner: schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}, child: schema.GroupKind{Group: "cert-manager.io", Kind: "CertificateRequest"}, producer: ProducerCertManager},
}

// ProducerEvidence is what the operator verified about an object before it
// decides who produced it.
type ProducerEvidence struct {
	// Rendered: the object is in the inventory of a release the operator applied.
	Rendered bool
	// Controller is the kind of the owner reference with controller: true,
	// after the operator read that owner and matched its UID. Nil when none.
	Controller *schema.GroupKind
	// IssuedForCertificate: a Certificate in the namespace names this Secret
	// in spec.secretName and the Secret carries that Certificate's
	// cert-manager.io/certificate-name annotation.
	IssuedForCertificate bool
	// WrittenBy is the platform controller whose field manager wrote the
	// object, read from metadata.managedFields. Empty when none.
	WrittenBy Producer
}

// ErrUnknownProducer: the evidence names no producer the matrix knows; the
// operator leaves the object alone.
var ErrUnknownProducer = errors.New("objectcontract: no known producer for the object")

// ResolveProducer returns the contract of an object from verified evidence of
// who produced it.
func ResolveProducer(gk schema.GroupKind, ev ProducerEvidence) (ObjectContract, error) {
	var producer Producer
	switch {
	case ev.Rendered && ev.Controller != nil:
		return ObjectContract{}, fmt.Errorf("%w: %s is in a rendered inventory and also controlled by a %s", ErrUnknownProducer, gk, ev.Controller)
	case ev.Rendered:
		producer = ProducerRenderer
	case ev.Controller != nil:
		for _, d := range derivations {
			if d.owner == *ev.Controller && d.child == gk {
				producer = d.producer
			}
		}
	case ev.IssuedForCertificate && gk == (schema.GroupKind{Kind: "Secret"}):
		producer = ProducerCertManager
	case ev.WrittenBy != "":
		producer = ev.WrittenBy
	}
	if producer == "" {
		return ObjectContract{}, fmt.Errorf("%w: %s %+v", ErrUnknownProducer, gk, ev)
	}
	c, ok := ContractFor(gk, producer)
	if !ok {
		return ObjectContract{}, fmt.Errorf("%w: %s from %s", ErrUnknownProducer, gk, producer)
	}
	return c, nil
}

// ObjectIdentity is the REST identity of an object: what the API server
// stores it under, the same at every API version.
type ObjectIdentity struct {
	Group     string
	Resource  string
	Kind      string
	Namespace string
	Name      string
}

func (id ObjectIdentity) String() string {
	return fmt.Sprintf("%s.%s %s/%s", id.Resource, id.Group, id.Namespace, id.Name)
}

// Kinds returns the registry of every kind the matrix knows.
func Kinds() []KindInfo { return slices.Clone(kindRegistry) }

// Contracts returns every object contract of the matrix.
func Contracts() []ObjectContract { return slices.Clone(objectContracts) }
