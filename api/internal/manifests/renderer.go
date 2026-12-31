// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package manifests generates Kubernetes manifests for tenant applications.
//
// C-02 fix: Manifest generation moved from the build pipeline (Argo Workflow CWT)
// to the API (control plane). This is the correct separation of concerns for a PaaS:
//   - Build plane: produces container images (BuildKit)
//   - Control plane: decides what to deploy (manifest generation + gitops-push)
//
// The build pipeline no longer generates manifests or pushes to GitOps. It only
// builds images and exits. The API detects completion, generates manifests from
// the app spec + image info, and handles the entire release flow.
//
// MOD-1 fix: Uses typed Go structs + sigs.k8s.io/yaml for serialization instead of
// fmt.Sprintf string concatenation. This prevents YAML corruption from special chars.
//
// MOD-5 fix: sigs.k8s.io/yaml marshals maps with sorted keys, producing deterministic
// output that avoids unnecessary GitOps diffs.
//
// LEVE-2 fix: IngressRoute TLS uses empty struct (tls: {}) to reference the default
// TLSStore instead of certResolver: letsencrypt.
package manifests

import (
	"errors"
	"fmt"
	"strings"
)

// K8sDoc is a single Kubernetes manifest document with the identity
// IdentifyDocument reads from its structured fields. Plan v1.2 T4.1: typed
// output so downstream consumers (kubeconform, drift detection, dispatch by
// Kind) can act on structured fields instead of re-parsing the joined string.
type K8sDoc struct {
	Kind      string
	Name      string
	Namespace string
	YAML      string
}

// Concat joins K8sDoc.YAML payloads into a single multi-document YAML
// string. Plan v1.2 T4.1 + EC-10 (v1.1): each doc's trailing newline is
// trimmed before joining so the separator does not produce "\n\n---\n".
// Plan v1.2 T4.3 (O2): uses strings.Builder with a size hint to avoid the
// quadratic copy cost of repeated strings.Join calls.
func Concat(docs []K8sDoc) string {
	if len(docs) == 0 {
		return ""
	}
	estimate := 0
	for i := range docs {
		estimate += len(docs[i].YAML) + len("\n---\n")
	}
	var b strings.Builder
	b.Grow(estimate)
	for i := range docs {
		body := strings.TrimRight(docs[i].YAML, "\n")
		if i > 0 {
			b.WriteString("\n---\n")
		}
		b.WriteString(body)
	}
	return b.String()
}

// --- Public API ---

// CustomDomainInput represents a verified custom domain to include in manifests.
// MEET-2026-04-05-033: Custom Domains feature.
type CustomDomainInput struct {
	Domain    string // FQDN (e.g., "api.mycompany.com")
	ID        string // Domain row ID for traceability
	CFManaged bool   // v2: true if domain uses CF Zone (TLS at CF edge, no cert-manager Certificate needed)
}

// AutoscalingConfig defines horizontal pod autoscaler settings.
// When present on an app, an HPA resource is generated alongside the Deployment.
// When MinReplicas is 0, KEDA ScaledObject is generated instead of HPA for scale-to-zero.
type AutoscalingConfig struct {
	MinReplicas    int // Minimum replicas (default: 1, 0 = scale-to-zero via KEDA)
	MaxReplicas    int // Maximum replicas (default: 3)
	TargetCPU      int // Target CPU utilization percentage (default: 80)
	TargetMemory   int // Target memory utilization percentage (0: the HPA scales on CPU alone)
	CooldownPeriod int // Seconds before scale-to-zero (default: 300, only when MinReplicas = 0)
}

// Service type values mirror services.schema.json (server | worker). An empty
// or unknown type renders as a server. A run renders nothing: a workflow starts it, and a
// render that is handed one is refused rather than rendering it as a server.
const (
	ServiceTypeServer = "server"
	ServiceTypeWorker = "worker"
	ServiceTypeRun    = "run"
)

// ErrRunRendered is returned for a render handed a run: a run is a definition a workflow
// starts, and its presence in a release starts nothing (phase 6.1 of #1062).
var ErrRunRendered = errors.New("manifests: a run renders no workload; leave it out of the render (deploycontracts.BuildManifestApps does)")

// AppManifestInput contains everything needed to generate manifests for a single app.
// DefaultHealthPath is the path the probes request when the app declares no
// healthcheck.
const DefaultHealthPath = "/health"

// DefaultAppPort is the port a server app listens on, and its probes request,
// when services.json declares none.
const DefaultAppPort = 3000

type AppManifestInput struct {
	Name     string            // e.g., "api", "worker", "dashboard"
	Type     string            // "server", "worker", "frontend"
	Port     int               // Container port (server/frontend only)
	ImageRef string            // Full image reference
	Secrets  []string          // Secret names from loopzero.yaml (injected via envFrom)
	Env      map[string]string // Environment variables
	Replicas int               // Desired replica count (default: 1 when 0)

	// HealthPath is the HTTP path the startup, readiness and liveness probes
	// request: the `healthcheck` the app's services.json declares. Empty means
	// DefaultHealthPath, which is also what builds stored before the field
	// existed get.
	HealthPath string

	// Autoscaling configures HPA generation. When non-nil, an HPA is rendered
	// alongside the Deployment and the Deployment replicas are set to MinReplicas.
	Autoscaling *AutoscalingConfig

	// CustomDomains are active custom domains for this app (MEET-2026-04-05-033).
	// Each generates an additional IngressRoute + Certificate alongside the auto-generated one.
	CustomDomains []CustomDomainInput

	// SecretVersion is the version of the app's own secrets a snapshot pins, nil when the
	// app has none. Only RenderSnapshot reads it; RenderDocs refuses it.
	SecretVersion *SecretVersionPin
}

// RenderInput contains everything needed to generate manifests for a full deployment.
type RenderInput struct {
	TenantID    string
	ProjectID   string
	Environment string
	BuildID     string
	ReleaseID   string
	BaseDomain  string
	Apps        []AppManifestInput

	// EnvironmentSecretVersion is the version of the secrets set without an app a snapshot
	// pins for every app, nil when the environment has none. Only RenderSnapshot reads it;
	// RenderDocs refuses it.
	EnvironmentSecretVersion *SecretVersionPin

	// Configurable defaults (arch-cp-006). Zero values fall back to built-in defaults.
	// B14 (MEET-2026-04-23-058): ClusterIssuerName is REQUIRED — no fallback.
	// Set from Config.ClusterIssuer (env LOOP_RUNTIME_CLUSTER_ISSUER). Empty = RenderDocs error.
	ClusterIssuerName string // Required — no default; RenderDocs returns an error when empty
	GatewayNamespace  string // Default: "loop-runtime-system"

	// CustomDomainTLSAtEdge is true where loop-edge terminates TLS for custom domains
	// (Config.CustomDomainTLS "edge"). The customer's name then resolves to the edge, never
	// to the cell, so the cell asks for no certificate for it: the domain's route serves the
	// hop from the cell's origin load balancer with the certificate the cell already has.
	CustomDomainTLSAtEdge bool
	DefaultCPURequest     string // Default: "100m"
	DefaultMemoryRequest  string // Default: "128Mi"
	DefaultCPULimit       string // Default: "500m"
	DefaultMemoryLimit    string // Default: "512Mi"

	// argo-rollouts-progressive-delivery-plan T1.2 — Progressive delivery fields.
	//
	// Plan is the tenant subscription plan ("starter", "pro", "team",
	// "enterprise"). It selects the canary strategy steps (D2) and the
	// PriorityClass of the app pods (#682). Required: callers get it from
	// ResolvePlan, the one source every render path reads.
	Plan string

	// AppRequestBodyLimit is the largest request body, in bytes, an app route of this tenant
	// takes (getloopscale/loop-runtime#678), or NoRequestBodyLimit. Required when an app has
	// a public route: callers get it from ResolveTenantPlan, with the plan.
	AppRequestBodyLimit int64

	// PrometheusAddress is the Prometheus URL the AnalysisTemplate queries
	// (D6). Must be reachable from the workload cluster — for k3d local
	// dev this is typically "http://172.18.0.X:30090" (mgmt cluster
	// NodePort). Empty disables Prometheus-driven canary analysis (steps
	// without analysis still run pause/setWeight).
	PrometheusAddress string

	// ProgressiveDelivery controls whether to emit Rollout (canary) or
	// legacy Deployment manifests (D8). Callers fill it from
	// config.Config.ProgressiveDelivery (env LOOP_RUNTIME_PROGRESSIVE_DELIVERY,
	// default on), so an operator can revert to legacy Deployment during an
	// incident rollback.
	ProgressiveDelivery bool

	// Paused renders the environment paused (slice 3 of the operator plan): every app's
	// canonical ScaledObject carries cellapi.PausedReplicasAnnotation at
	// cellapi.PausedReplicas, and every route of the environment leads to the
	// cellapi.PausedServiceName Service, which the cell keeps. It needs PermanentScaleChain,
	// which gives every app that ScaledObject. Only the operator's snapshot
	// (RenderSnapshot) is rendered with it; the delivery renderer sets it from the
	// environment's pause (ports.DeliveryPauseState.Effective) and the changes the starting
	// operation carries.
	Paused bool

	// PermanentScaleChain renders the canonical ScaledObject for every workload, a fixed
	// count included (minimum and maximum at that count), so a scale, a pause or a resume
	// only changes objects the confirmed revision already has (#1710). RenderSnapshot sets
	// it; the GitOps render leaves it off. The operator's snapshot holds no
	// cellapi.PausedServiceName nor interceptor Service: the cell keeps one of each in every
	// delivery namespace, outside the roots, and the routes name them.
	PermanentScaleChain bool

	// CellOperatorLevel is the level of the operator of the cell a snapshot is for, which
	// RenderSnapshot alone reads: a canary needs CanaryOperatorLevel, and below it every
	// server is delivered directly, with the cell as its reason. Zero is a cell that has
	// announced no level, which runs no canary; no caller sets it until the cell's agent
	// announces its level (#1894). Render ignores it: a GitOps cell's canary
	// is an Argo Rollout.
	CellOperatorLevel int

	// LeanResources halves the fallback resource defaults (the Default*
	// fields above still win when set) to fit 100 apps in the current DO dev
	// runtime cluster while a droplet quota increase is in flight. Callers
	// fill it from config.Config.LeanResources (env LOOP_RUNTIME_LEAN_RESOURCES).
	LeanResources bool

	// CanaryPausePercent scales every pause of the canary steps: 100 renders the plan's
	// pauses, 10 renders a 30s pause as 3s, and no pause goes below one second. The steps
	// and their weights stay the plan's. Zero is 100. Callers fill it from
	// config.Config.CanaryPausePercent (env LOOP_RUNTIME_CANARY_PAUSE_PERCENT).
	CanaryPausePercent int
}

// RenderDocs generates Kubernetes manifests (Deployment, Service,
// IngressRoute, Rollout, …) for every app in the input as typed K8sDoc
// values. Plan v1.2 T4.1 — new authoritative API. Existing callers may
// keep using Render() (which delegates here + Concat).
//
// B14 (MEET-2026-04-23-058): ClusterIssuerName is required. Callers MUST
// populate it from Config.ClusterIssuer (env LOOP_RUNTIME_CLUSTER_ISSUER).
func RenderDocs(input RenderInput) ([]K8sDoc, error) {
	if hasSecretPins(input) {
		return nil, ErrPinnedSecretOutsideSnapshot
	}
	perApp, shared, err := renderAppDocs(input, false)
	if err != nil {
		return nil, err
	}
	var docs []K8sDoc
	for _, d := range perApp {
		docs = append(docs, d...)
	}
	return append(docs, shared...), nil
}

// renderAppDocs renders every app of the input, the documents of each app apart, and the
// documents the environment's apps share (the interceptor's Service), in the order
// RenderDocs emits them. A render that names one object twice, within an app or across two,
// is refused before anything is written. pinSecrets mounts the Secrets of the pinned secret
// versions, the snapshot's, in place of those the secret sync keeps current.
func renderAppDocs(input RenderInput, pinSecrets bool) ([][]K8sDoc, []K8sDoc, error) {
	if input.ClusterIssuerName == "" {
		return nil, nil, fmt.Errorf("manifests.Render: ClusterIssuerName is required (B14 — wire from Config.ClusterIssuer)")
	}
	if input.Plan == "" {
		return nil, nil, fmt.Errorf("manifests.Render: Plan is required: resolve it with ResolvePlan, so every render of a release names the same PriorityClass (#682)")
	}
	if input.Paused && !input.PermanentScaleChain {
		return nil, nil, fmt.Errorf("manifests.Render: Paused needs PermanentScaleChain: only the canonical ScaledObject of every app holds it at zero, and only the paused Service takes its routes")
	}
	if input.PermanentScaleChain && input.ProgressiveDelivery {
		return nil, nil, fmt.Errorf("manifests.Render: PermanentScaleChain is the direct path's: an Argo Rollout is scaled by an HPA of its own, not by the canonical ScaledObject")
	}
	for _, app := range input.Apps {
		if app.Type == ServiceTypeRun {
			return nil, nil, fmt.Errorf("%w: app %q", ErrRunRendered, app.Name)
		}
		if app.Type != ServiceTypeWorker && input.AppRequestBodyLimit == 0 {
			return nil, nil, fmt.Errorf("manifests.Render: AppRequestBodyLimit is required for the route of app %q: resolve it with ResolveTenantPlan (#678)", app.Name)
		}
	}
	scope, err := newRenderScope(input)
	if err != nil {
		return nil, nil, err
	}
	scope.pinSecrets = pinSecrets
	perApp := make([][]K8sDoc, 0, len(input.Apps))
	var all []K8sDoc
	for _, app := range input.Apps {
		// T3.3 (plan simplify-deploy-loopzerokit-only v2.0): frontend/static delivery
		// removed — the fixed stack is server|worker only (D5). Unknown/empty
		// types default to server.
		render := renderServerApp
		if !appIsRouted(app.Type) {
			render = renderWorkerApp
		}
		raw, err := render(scope, chainedApp(input, app))
		if err != nil {
			return nil, nil, fmt.Errorf("manifests: app %q: %w", app.Name, err)
		}
		docs := make([]K8sDoc, 0, len(raw))
		for _, body := range raw {
			docs = append(docs, K8sDoc{YAML: body})
		}
		perApp = append(perApp, docs)
		all = append(all, docs...)
	}
	sharedRaw, err := buildEnvironmentRouting(scope)
	if err != nil {
		return nil, nil, fmt.Errorf("manifests: environment routing: %w", err)
	}
	shared := make([]K8sDoc, 0, len(sharedRaw))
	for _, body := range sharedRaw {
		shared = append(shared, K8sDoc{YAML: body})
	}
	all = append(all, shared...)
	// Identity comes from each document's structured fields, and a render
	// that names one object twice is refused before anything is written.
	ids, err := CheckUniqueObjects(all)
	if err != nil {
		return nil, nil, err
	}
	i := 0
	for _, docs := range append(perApp, shared) {
		for j := range docs {
			docs[j].Kind, docs[j].Name, docs[j].Namespace = ids[i].Kind, ids[i].Name, ids[i].Namespace
			i++
		}
	}
	return perApp, shared, nil
}

// Render generates Kubernetes manifests (Deployment, Service, IngressRoute)
// for all apps. Returns the combined YAML as a single string with
// documents separated by "---". Plan v1.2 T4.1: thin wrapper over
// RenderDocs + Concat. Plan v1.2 T3.1: returns error instead of panicking.
func Render(input RenderInput) (string, error) {
	docs, err := RenderDocs(input)
	if err != nil {
		return "", err
	}
	return Concat(docs), nil
}

// Disk an app may use on its node (getloopscale/loop-runtime#671). The root filesystem is
// read only, so an app writes to /tmp and to its log, both on the node's disk. Without a
// bound, one app fills the disk and the kubelet evicts its neighbours; with one, the
// kubelet evicts that pod alone (observed on staging on 2026-12-16: an emptyDir over its
// sizeLimit was evicted in about 35 seconds).
//
// The values are a first, conservative bound, to calibrate with usage measured per tenant:
// 512Mi of /tmp matches the loopsandbox's ceiling for one tmpfs mount
// (loopsandbox internal/runtime/container/config.go), and the 1Gi limit leaves room for
// the container's logs beside a full /tmp. The operator's LimitRange gives the same
// default to any container that does not declare it (TenantLimitDefaultEphemeralStorage).
// AppServiceAccountName is the ServiceAccount every app pod runs as. A cell that delivers
// by operator admits only pods that run as the ServiceAccount of the environment's
// registration, which the API records from this one.
const AppServiceAccountName = "loop-runtime-app"

const (
	AppTmpSizeLimit            = "512Mi"
	AppEphemeralStorageRequest = "64Mi"
	AppEphemeralStorageLimit   = "1Gi"
)

// --- Default resolution helpers (arch-cp-006) ---

func (ri RenderInput) clusterIssuerName() string {
	// B14 (MEET-2026-04-23-058): no fallback. RenderDocs already refused an empty value.
	return ri.ClusterIssuerName
}

func (ri RenderInput) cpuRequest() string {
	if ri.DefaultCPURequest != "" {
		return ri.DefaultCPURequest
	}
	if ri.LeanResources {
		return "50m"
	}
	return "100m"
}

func (ri RenderInput) memoryRequest() string {
	if ri.DefaultMemoryRequest != "" {
		return ri.DefaultMemoryRequest
	}
	if ri.LeanResources {
		return "64Mi"
	}
	return "128Mi"
}

func (ri RenderInput) cpuLimit() string {
	if ri.DefaultCPULimit != "" {
		return ri.DefaultCPULimit
	}
	if ri.LeanResources {
		return "250m"
	}
	return "500m"
}

func (ri RenderInput) memoryLimit() string {
	if ri.DefaultMemoryLimit != "" {
		return ri.DefaultMemoryLimit
	}
	if ri.LeanResources {
		return "256Mi"
	}
	return "512Mi"
}
