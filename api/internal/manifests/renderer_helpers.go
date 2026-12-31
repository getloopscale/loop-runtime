// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/naming"
	sigsyaml "sigs.k8s.io/yaml"
)

// appHostname returns the flat hostname for an app.
// Format: {tenant}-{project}-{app}-{env}.{baseDomain}
// This produces a single-level subdomain under baseDomain, which is compatible
// with wildcard TLS certificates (*.dev.getloopscale.com covers all apps).
//
// FAANG canonical (J-25 sponsor walkthrough catch 2026-06-12): delegate to
// pkg/naming.AppHostname so the IngressRoute Host emitter AND the public
// URL emitter (status.go) share single source of truth for the formula.
// Previously the in-line composition here was duplicated (and subtly
// diverged) at api/internal/routes/status.go:252 — the simplified formula
// at status.go did NOT match the IngressRoute Host emitted by this
// renderer, so dashboard "Visit" URLs never matched any real Traefik
// route. Single source of truth in pkg/naming closes that catch.
func appHostname(tenantID, projectID, appName, environment, baseDomain string) string {
	return naming.AppHostname(tenantID, projectID, appName, environment, baseDomain)
}

// appIsRouted reports whether the renderer gives an app of this type a public route: every
// type but a worker, which runs without a Service, route or certificate.
func appIsRouted(appType string) bool {
	return appType != ServiceTypeWorker
}

// resourceName returns the namespace-unique name to use for K8s resources
// (Deployment, Service, IngressRoute, Certificate, HPA, ScaledObject, PDB)
// generated for an app inside a tenant environment namespace.
//
// **Why `<project>-<app>` instead of `<app>`**: tenant environment namespaces
// are SHARED across projects (`loop-runtime-{tenant}-{env}`), so two projects with an
// app of the same name (very common: `api`, `web`, `worker`) would generate
// colliding `Deployment/api` + `Service/api` — the second deploy silently
// overwrites the first, and Service.spec.selector matches pods from BOTH
// projects (label-based). Discovered live during dogfood Phase 3 / journey-01:
// `solo-server` deploy returned the body of a previous `dogfood-fb` pod
// because Service `api` was shared.
//
// **User-facing impact**: zero. Hosts already include the project segment
// (`<tenant>-<project>-<app>-<env>.<base>`); CLI commands accept `--app <name>`
// and resolve via the `runtime.getloopscale.com/app-name` label (still populated). Internal
// K8s names are an implementation detail of the PaaS, never surfaced.
func resourceName(projectID, appName string) string {
	return fmt.Sprintf("%s-%s", projectID, appName)
}

// MaxAppObjectName is the longest name of the 63-character objects the renderer makes for an
// app: the `app` label value, the Services and the certificate Secret, which
// naming.AppCertSecretName refuses past it.
const MaxAppObjectName = 63

// longestAppObjectSuffix is the longest suffix the renderer adds to resourceName in a name of
// at most MaxAppObjectName characters: the canary Service of a server app under progressive
// delivery.
const longestAppObjectSuffix = "-canary"

// MaxProjectName is the longest project name that still leaves room for an app of one
// character in every name of LongestAppObjectName: <project>-<a>-canary.
const MaxProjectName = MaxAppObjectName - len("-") - 1 - len(longestAppObjectSuffix)

// LongestAppObjectName returns the longest name of at most MaxAppObjectName characters the
// renderer makes for an app of appType (empty means server) in a project, with or without
// progressive delivery: <project>-<app> (the `app` label, and the Service of a server), for a
// server also its certificate Secret tls-<project>-<app>, and under progressive delivery its
// stable and canary Services. The API refuses an app whose name it makes longer than
// MaxAppObjectName before anything is rendered (#1428).
func LongestAppObjectName(project, app, appType string, progressive bool) string {
	longest := resourceName(project, app)
	if appType != "" && appType != ServiceTypeServer {
		return longest
	}
	longest = "tls-" + longest
	if progressive {
		longest = resourceName(project, app) + longestAppObjectSuffix
	}
	return longest
}

// MaxScaledObjectName is the longest ScaledObject name KEDA 2.21.2 reconciles: it copies the
// name into a label value (controllers/keda/scaledobject_controller.go,
// ensureScaledObjectLabel), and a label value holds 63 characters.
const MaxScaledObjectName = 63

// ScaledObjectName is the name of the ScaledObject the renderer makes for an autoscaled app of
// a project.
func ScaledObjectName(project, app string) string {
	return resourceName(project, app) + "-scaledobject"
}

// RendersScaledObject reports whether the renderer makes a ScaledObject for an app with
// autoscaling as, with or without progressive delivery: every autoscaled app without it, and
// only an app that scales to zero with it. It is the one decision maybeAutoscaler takes and the
// API checks the ScaledObject's name by (scaling.CheckScaledObjectName).
func RendersScaledObject(progressive bool, as *AutoscalingConfig) bool {
	return as != nil && (!progressive || isScaleToZero(as))
}

// WorkloadName is the name of the Deployment or Rollout the renderer makes for an app of a
// project: the name Argo CD reports the app's health under.
func WorkloadName(project, app string) string {
	return resourceName(project, app)
}

// commonLabels returns the standard labels for all resources.
//
// `app` carries the namespace-unique resource name (project-app) so Service
// selectors don't cross project boundaries. `runtime.getloopscale.com/app-name` keeps the
// raw user-declared app name for CLI queries (logs, status, scale, etc.).
func commonLabels(ri renderScope, app AppManifestInput) map[string]string {
	return map[string]string{
		"app":                                  resourceName(ri.ProjectID, app.Name),
		"app.kubernetes.io/managed-by":         "loop-runtime",
		"runtime.getloopscale.com/tenant":      ri.TenantID,
		"runtime.getloopscale.com/project":     ri.ProjectID,
		"runtime.getloopscale.com/app-name":    app.Name,
		"runtime.getloopscale.com/environment": ri.Environment,
		"runtime.getloopscale.com/app-type":    app.Type,
	}
}

// namespace returns the Kubernetes namespace for a tenant environment.
func int64Ptr(v int64) *int64 { return &v }

// intPtr returns a pointer to v. Used where 0 must stay distinguishable from
// unset — e.g. Rollout scaleDownDelaySeconds (#61).
func intPtr(v int) *int { return &v }

// renderScope is one render's input plus the namespace it renders into,
// resolved once through naming.Namespace so every resource agrees on it and an
// invalid one fails the render instead of reaching the cluster.
type renderScope struct {
	RenderInput
	ns string
	// pinSecrets: the pods mount the Secrets of the pinned secret versions (a snapshot).
	pinSecrets bool
}

func newRenderScope(ri RenderInput) (renderScope, error) {
	ns, err := naming.Namespace(ri.TenantID, ri.ProjectID, ri.Environment)
	if err != nil {
		return renderScope{}, fmt.Errorf("manifests: namespace: %w", err)
	}
	return renderScope{RenderInput: ri, ns: ns}, nil
}

// docSet collects rendered YAML documents and keeps the first marshal error,
// so a builder adds resources in a straight line and reports one failure.
type docSet struct {
	docs []string
	err  error
}

// add serializes v with sigs.k8s.io/yaml, which marshals to JSON first (sorted
// keys) and so produces the same output regardless of map iteration order.
func (d *docSet) add(v interface{}) {
	if d.err != nil {
		return
	}
	data, err := sigsyaml.Marshal(v)
	if err != nil {
		d.err = fmt.Errorf("manifests: marshal %T: %w", v, err)
		return
	}
	d.docs = append(d.docs, strings.TrimSpace(string(data)))
}

func (d *docSet) addAll(docs []string, err error) {
	if d.err != nil {
		return
	}
	if err != nil {
		d.err = err
		return
	}
	d.docs = append(d.docs, docs...)
}

func (d *docSet) result() ([]string, error) {
	if d.err != nil {
		return nil, d.err
	}
	return d.docs, nil
}

// permanentChainCPU is the CPU target of the canonical ScaledObject of a fixed app, whose
// equal bounds leave the target nothing to change.
const permanentChainCPU = 80

// chainedApp is app as the render scales it. With the permanent scale chain an app of fixed
// replicas gets autoscaling with its replicas as both bounds, so its canonical ScaledObject
// scales it like any other; the other renders keep the app as it is.
func chainedApp(input RenderInput, app AppManifestInput) AppManifestInput {
	if !input.PermanentScaleChain || app.Autoscaling != nil {
		return app
	}
	n := replicasForApp(app)
	app.Autoscaling = &AutoscalingConfig{MinReplicas: n, MaxReplicas: n, TargetCPU: permanentChainCPU}
	return app
}

// maybeAutoscaler appends the autoscaler of an autoscaled app.
//
// Without progressive delivery it is the canonical KEDA ScaledObject in every mode, named after
// the Deployment and targeting it, and KEDA derives the only HPA from it: a mode change is a
// new configuration of that ScaledObject, never another controller (the chain admission of
// operators/internal/scalebounds refuses anything else). Scale to zero, MinReplicas 0 with
// MaxReplicas above 0, adds the HTTP add-on's InterceptorRoute for a server, and the
// ScaledObject carries the external-push trigger that names it.
//
// With progressive delivery the workload is an Argo Rollout, which the chain admission does
// not admit as a target: an HPA of its own, or a ScaledObject that takes the Rollout's HPA over
// to scale to zero. The canary pull requests of #1071 replace the Rollout; until then the
// scale guards are not registered in a cell (#1160).
func maybeAutoscaler(docs *docSet, ri renderScope, app AppManifestInput) {
	if app.Autoscaling == nil {
		return
	}
	if !RendersScaledObject(ri.ProgressiveDelivery, app.Autoscaling) {
		docs.add(buildHPA(ri, app))
		return
	}
	docs.add(buildScaledObject(ri, app))
	if receivesInterceptorRoute(app) {
		docs.add(buildInterceptorRoute(ri, app))
	}
}

// receivesInterceptorRoute reports whether an app scales to zero behind the interceptor: a
// server (workers receive no HTTP) whose autoscaling goes down to zero.
func receivesInterceptorRoute(app AppManifestInput) bool {
	return isScaleToZero(app.Autoscaling) && (app.Type == ServiceTypeServer || app.Type == "")
}

// isScaleToZero returns true when autoscaling is explicitly configured for
// scale-to-zero. MinReplicas must be 0 AND MaxReplicas must be > 0 (explicitly set).
// A zero-value AutoscalingConfig (all 0s) is treated as HPA with defaults, not KEDA.
// Returns false for nil AutoscalingConfig (no autoscaling configured).
func isScaleToZero(as *AutoscalingConfig) bool {
	return as != nil && as.MinReplicas == 0 && as.MaxReplicas > 0
}

// renderServerApp generates Deployment + Service + IngressRoute for a server app.
//
// argo-rollouts-progressive-delivery-plan T1.4: when ProgressiveDelivery=true,
// emits Rollout + 2 Services (stable+canary) + TraefikService + AnalysisTemplate
// (when PrometheusAddress configured). IngressRoute points to the TraefikService
// for weighted routing. Legacy path (Deployment + Service) preserved when flag false.
func renderServerApp(ri renderScope, app AppManifestInput) ([]string, error) {
	port := app.Port
	if port == 0 {
		port = 3000 // sensible default
	}

	var docs docSet
	if ri.ProgressiveDelivery {
		// Rollout + 2 Services (stable/canary) + TraefikService.
		docs.add(buildRollout(ri, app, port))
		docs.add(buildPDB(ri, app))
		docs.add(buildStableService(ri, app, port))
		docs.add(buildCanaryService(ri, app, port))
		docs.add(buildTraefikService(ri, app, port))
		// AnalysisTemplate is only emitted when Prometheus is configured.
		if ri.PrometheusAddress != "" {
			docs.add(buildAnalysisTemplate(ri, app, port))
		}
	} else {
		// Legacy path (D8 fallback).
		docs.add(buildDeployment(ri, app, port))
		docs.add(buildPDB(ri, app))
		docs.add(buildService(ri, app, port))
	}
	docs.addAll(buildIngressResources(ri, app, port))
	maybeAutoscaler(&docs, ri, app)
	return docs.result()
}

// renderWorkerApp generates Deployment+PDB (legacy) or Rollout+PDB (progressive).
// Workers receive no traffic — no Service/IngressRoute/TraefikService.
// In progressive mode, Rollout uses pause-only steps (workerCanarySteps).
func renderWorkerApp(ri renderScope, app AppManifestInput) ([]string, error) {
	var docs docSet
	if ri.ProgressiveDelivery {
		docs.add(buildRollout(ri, app, 0))
	} else {
		docs.add(buildDeployment(ri, app, 0))
	}
	docs.add(buildPDB(ri, app))
	maybeAutoscaler(&docs, ri, app)
	return docs.result()
}

// T3.3 (plan simplify-deploy-loopzerokit-only v2.0): renderFrontendApp removed —
// frontend/static delivery is no longer supported (server|worker only).
