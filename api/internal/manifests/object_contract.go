// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// ObjectOrigin says who produces an object in a tenant namespace, and so who
// writes it, who checks it and who cleans it up.
type ObjectOrigin string

const (
	// OriginRenderer: the renderer emits it and the cell operator applies,
	// checks and deletes it.
	OriginRenderer ObjectOrigin = "renderer"
	// OriginPlatformController: a trusted platform controller writes it (the
	// environment controller, the secret sync); the cell operator only reads it.
	OriginPlatformController ObjectOrigin = "platform-controller"
	// OriginDerived: a third-party controller derives it from a rendered
	// object (a ReplicaSet from a Rollout, a Secret from a Certificate); its
	// owner reference carries its lifecycle.
	OriginDerived ObjectOrigin = "derived"
)

// ApplyPolicy is how the cell operator writes an object.
type ApplyPolicy string

const (
	// ApplyServerSide: server-side apply with the operator's field manager,
	// never forcing a field the matrix gives to another owner.
	ApplyServerSide ApplyPolicy = "server-side-apply"
	// ApplyCreateOnly: a deterministic CREATE; later writes touch only the
	// fields the protocol names (a run's Job: suspension and cancellation).
	ApplyCreateOnly ApplyPolicy = "create-only"
	// ApplyNone: the operator never writes it.
	ApplyNone ApplyPolicy = "none"
)

// HealthRule names the check that makes an object healthy.
type HealthRule string

const (
	HealthRolloutHealthy      HealthRule = "rollout-healthy"      // status.phase Healthy at the current generation
	HealthDeploymentAvailable HealthRule = "deployment-available" // Available and updated replicas at the observed generation
	HealthExists              HealthRule = "exists"               // present with the applied content
	HealthScalerReady         HealthRule = "scaler-ready"         // Ready condition true at the observed generation
	HealthCertificateReady    HealthRule = "certificate-ready"    // Ready condition true for the requested hosts
	HealthJobTerminal         HealthRule = "job-terminal"         // Complete or Failed, per the run protocol
	HealthNotChecked          HealthRule = "not-checked"          // the operator does not gate on it
)

// DeletionRule names how an object goes away.
type DeletionRule string

const (
	DeleteBackground       DeletionRule = "background"         // DELETE with background propagation, then confirm absence
	DeleteForegroundNoPods DeletionRule = "foreground-no-pods" // foreground propagation, owner checked, no pod left
	DeleteByOwner          DeletionRule = "by-owner"           // garbage collected through its owner reference
	DeleteNever            DeletionRule = "never"              // the operator never deletes it
)

// ObjectContract is one row of the type matrix: everything the cell operator
// needs to know about a kind before it writes, checks or deletes one.
type ObjectContract struct {
	Group    string
	Kind     string
	Resource string // the plural REST resource
	// Version is the API version the renderer writes.
	Version string
	// ServedVersions are the versions the installed API serves for the kind;
	// a document at any of them names the same REST object.
	ServedVersions []string
	Namespaced     bool
	Origin         ObjectOrigin
	// Component is the installed software that serves the kind, at the
	// version the platform installs (Observed on the staging cell-0 cluster,
	// Kubernetes v1.34.11, on 2026-12-21).
	Component string
	Apply     ApplyPolicy
	// FieldOwners lists the fields another controller writes, with that
	// controller; the operator never sets or forces them.
	FieldOwners map[string]string
	Health      HealthRule
	Deletion    DeletionRule
	// RecreateOnImmutableChange allows a delete and create when an apply is
	// refused for an immutable field.
	RecreateOnImmutableChange bool
}

const (
	componentKubernetes   = "kubernetes v1.34.11"
	componentRollouts     = "argo-rollouts v1.7.2"
	componentKEDA         = "keda 2.16.1"
	componentKEDAHTTP     = "keda-add-ons-http 0.8.0"
	componentTraefik      = "traefik v3.8.2"
	componentCertManager  = "cert-manager v1.21.4"
	componentESO          = "external-secrets v0.18.2"
	ownerAutoscaler       = "the workload's autoscaler (HPA or KEDA)"
	ownerRolloutsTraffic  = "argo-rollouts traffic routing"
	ownerRolloutsSelector = "argo-rollouts service selector"
)

// objectContracts is the type matrix. The renderer may emit only the kinds
// with OriginRenderer, at their Version.
var objectContracts = []ObjectContract{
	{Group: "apps", Kind: "Deployment", Resource: "deployments", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKubernetes, Apply: ApplyServerSide,
		FieldOwners: map[string]string{"spec.replicas": ownerAutoscaler},
		Health:      HealthDeploymentAvailable, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "argoproj.io", Kind: "Rollout", Resource: "rollouts", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentRollouts, Apply: ApplyServerSide,
		FieldOwners: map[string]string{"spec.replicas": ownerAutoscaler},
		Health:      HealthRolloutHealthy, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "", Kind: "Service", Resource: "services", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKubernetes, Apply: ApplyServerSide,
		FieldOwners: map[string]string{"spec.selector.rollouts-pod-template-hash": ownerRolloutsSelector},
		Health:      HealthExists, Deletion: DeleteBackground, RecreateOnImmutableChange: true},
	{Group: "keda.sh", Kind: "ScaledObject", Resource: "scaledobjects", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKEDA, Apply: ApplyServerSide,
		Health: HealthScalerReady, Deletion: DeleteBackground},
	{Group: "http.keda.sh", Kind: "HTTPScaledObject", Resource: "httpscaledobjects", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKEDAHTTP, Apply: ApplyServerSide,
		Health: HealthScalerReady, Deletion: DeleteBackground},
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler", Resource: "horizontalpodautoscalers", Version: "v2", ServedVersions: []string{"v2", "v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKubernetes, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "IngressRoute", Resource: "ingressroutes", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentTraefik, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "Middleware", Resource: "middlewares", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentTraefik, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "traefik.io", Kind: "TraefikService", Resource: "traefikservices", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentTraefik, Apply: ApplyServerSide,
		FieldOwners: map[string]string{"spec.weighted.services[].weight": ownerRolloutsTraffic},
		Health:      HealthExists, Deletion: DeleteBackground},
	{Group: "cert-manager.io", Kind: "Certificate", Resource: "certificates", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentCertManager, Apply: ApplyServerSide,
		Health: HealthCertificateReady, Deletion: DeleteBackground},
	{Group: "argoproj.io", Kind: "AnalysisTemplate", Resource: "analysistemplates", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentRollouts, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	{Group: "policy", Kind: "PodDisruptionBudget", Resource: "poddisruptionbudgets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKubernetes, Apply: ApplyServerSide,
		Health: HealthExists, Deletion: DeleteBackground},
	// A run's Job: one deterministic CREATE per execution request. The Job
	// controller owns its status and pods; the WorkflowRun owns the inventory.
	{Group: "batch", Kind: "Job", Resource: "jobs", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginRenderer, Component: componentKubernetes, Apply: ApplyCreateOnly,
		FieldOwners: map[string]string{"status": "the Job controller"},
		Health:      HealthJobTerminal, Deletion: DeleteForegroundNoPods},

	// Written by trusted platform controllers, read by the cell operator.
	{Group: "networking.k8s.io", Kind: "NetworkPolicy", Resource: "networkpolicies", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginPlatformController, Component: componentKubernetes, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},
	{Group: "external-secrets.io", Kind: "ExternalSecret", Resource: "externalsecrets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginPlatformController, Component: componentESO, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},
	{Group: "", Kind: "ConfigMap", Resource: "configmaps", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginPlatformController, Component: componentKubernetes, Apply: ApplyNone,
		Health: HealthNotChecked, Deletion: DeleteNever},

	// Derived by third-party controllers from rendered objects.
	{Group: "apps", Kind: "ReplicaSet", Resource: "replicasets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginDerived, Component: componentKubernetes, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "", Kind: "Pod", Resource: "pods", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginDerived, Component: componentKubernetes, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "", Kind: "Secret", Resource: "secrets", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginDerived, Component: componentKubernetes, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "argoproj.io", Kind: "AnalysisRun", Resource: "analysisruns", Version: "v1alpha1", ServedVersions: []string{"v1alpha1"}, Namespaced: true,
		Origin: OriginDerived, Component: componentRollouts, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
	{Group: "cert-manager.io", Kind: "CertificateRequest", Resource: "certificaterequests", Version: "v1", ServedVersions: []string{"v1"}, Namespaced: true,
		Origin: OriginDerived, Component: componentCertManager, Apply: ApplyNone, Health: HealthNotChecked, Deletion: DeleteByOwner},
}

// ContractFor returns the matrix row of a kind.
func ContractFor(gk schema.GroupKind) (ObjectContract, bool) {
	for _, c := range objectContracts {
		if c.Group == gk.Group && c.Kind == gk.Kind {
			return c, true
		}
	}
	return ObjectContract{}, false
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

// IdentifyDocument decodes one manifest document and returns the REST
// identity of the object it describes, read from its structured fields. It
// refuses a document that is not exactly one object of a kind the matrix
// knows, at a version the API serves, with a name and, for a namespaced
// kind, a namespace.
func IdentifyDocument(body []byte) (ObjectIdentity, schema.GroupVersionKind, error) {
	if hasSecondDocument(body) {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: a document holds more than one object")
	}
	var head struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(body, &head); err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: document is not an object: %w", err)
	}
	if head.APIVersion == "" || head.Kind == "" {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: document has no apiVersion or kind")
	}
	gv, err := schema.ParseGroupVersion(head.APIVersion)
	if err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: apiVersion %q: %w", head.APIVersion, err)
	}
	gvk := gv.WithKind(head.Kind)
	contract, ok := ContractFor(gvk.GroupKind())
	if !ok {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s is not in the type matrix", gvk.GroupKind())
	}
	if !slices.Contains(contract.ServedVersions, gv.Version) {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s is not served at %s (served: %v)", gvk.GroupKind(), gv.Version, contract.ServedVersions)
	}
	if head.Metadata.Name == "" {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s has no metadata.name", gvk.GroupKind())
	}
	if contract.Namespaced && head.Metadata.Namespace == "" {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s %s has no metadata.namespace", gvk.GroupKind(), head.Metadata.Name)
	}
	return ObjectIdentity{
		Group: contract.Group, Resource: contract.Resource, Kind: contract.Kind,
		Namespace: head.Metadata.Namespace, Name: head.Metadata.Name,
	}, gvk, nil
}

// hasSecondDocument reports a YAML document separator after the first
// non-empty content.
func hasSecondDocument(body []byte) bool {
	lines := bytes.Split(body, []byte("\n"))
	content := false
	for _, line := range lines {
		trimmed := bytes.TrimRight(line, " \t\r")
		if bytes.Equal(trimmed, []byte("---")) || bytes.HasPrefix(trimmed, []byte("--- ")) {
			if content {
				return true
			}
			continue
		}
		if len(bytes.TrimSpace(trimmed)) > 0 && !bytes.HasPrefix(bytes.TrimSpace(trimmed), []byte("#")) {
			content = true
		}
	}
	return false
}

// CheckUniqueObjects identifies every document and refuses the set when two
// of them name the same REST object, at any API versions, before anything is
// written.
func CheckUniqueObjects(docs []K8sDoc) ([]ObjectIdentity, error) {
	ids := make([]ObjectIdentity, 0, len(docs))
	seen := make(map[ObjectIdentity]int, len(docs))
	for i, doc := range docs {
		id, _, err := IdentifyDocument([]byte(doc.YAML))
		if err != nil {
			return nil, fmt.Errorf("manifests: document %d: %w", i, err)
		}
		if first, dup := seen[id]; dup {
			return nil, fmt.Errorf("manifests: documents %d and %d are the same object %s", first, i, id)
		}
		seen[id] = i
		ids = append(ids, id)
	}
	return ids, nil
}
