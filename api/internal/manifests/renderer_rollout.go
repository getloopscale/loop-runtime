// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package manifests — Argo Rollouts (canary progressive delivery).
//
// argo-rollouts-progressive-delivery-plan T1.3.
//
// This file implements the Rollout-based progressive delivery rendering:
//   - buildRollout: replaces buildDeployment when ProgressiveDelivery=true
//   - buildStableService / buildCanaryService: 2 Services for traffic split
//   - buildTraefikService: weighted routing CRD
//   - buildAnalysisTemplate: Prometheus-driven canary validation
//   - canaryStepsForPlan: per-plan canary strategy (D2)
//   - buildAppContainer / buildAppPodSpec: shared with buildDeployment
//
// The renderServerApp / renderWorkerApp / renderFrontendApp paths in
// renderer_helpers.go select between Deployment (legacy) and Rollout
// (progressive) based on ri.ProgressiveDelivery.

package manifests

import (
	"fmt"
	"sort"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// buildRollout creates an Argo Rollouts Rollout resource for an app.
// Replaces buildDeployment when ProgressiveDelivery=true (D8).
//
// Workers (no traffic) get a Rollout with simple pause-only steps.
// Server/frontend apps get full canary with TraefikService weighted
// routing + Prometheus AnalysisTemplate when configured.
func buildRollout(ri renderScope, app AppManifestInput, port int) k8sRollout {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	selectorLabels := map[string]string{
		"app":                              resName,
		"runtime.getloopscale.com/tenant":  ri.TenantID,
		"runtime.getloopscale.com/project": ri.ProjectID,
	}

	container := buildAppContainer(ri, app, port)
	podSpec := buildAppPodSpec(ri, container)

	// #61 — how long the OLD ReplicaSet survives promotion.
	//
	// DECISION: LoopRuntime promises a long-lived connection GRACEFUL RECONNECTION,
	// not SURVIVAL.
	//
	// Survival would mean a connection outlives the process that owns it, which
	// requires handing session state between pods. LoopRuntime does not do that, and
	// building it is an architecture change, not a config value. Promising
	// survival and delivering a severed socket is worse than promising
	// reconnection and delivering it.
	//
	// Three settings implement that contract and no more:
	//   preStop 5s        endpoint removal wins the race (buildAppPodSpec)
	//   grace   30s       the app sends a close frame and drains (buildAppPodSpec)
	//   scaleDownDelay    the old generation is not torn down the instant the
	//                     canary is promoted — here
	//
	// 60s covers the pod's own teardown budget (5 + 30) with margin, so the
	// ReplicaSet is never removed while its pods are still draining. It is
	// deliberately NOT minutes: the old ReplicaSet holds quota and delays the
	// NEXT rollout — including the rollback reached for when a canary is
	// actively serving errors. Buying a guarantee LoopRuntime does not make, at cost
	// on the incident path, is the wrong trade.
	//
	// Stated explicitly rather than left to the controller default: an unstated
	// default is not a promise, because nobody can tell whether it may change.
	scaleDownDelay := 60
	replicas := replicasForApp(app)

	// EC-5 fix: when progressive delivery + scale-to-zero, Rollout starts
	// with replicas: 1 (not 0) so the canary step has pods to execute. KEDA
	// scales DOWN after rollout completes via transfer-hpa-ownership.
	if replicas == 0 {
		replicas = 1
	}

	// Worker apps: simple pause-only steps (no traffic to weight).
	// Server/frontend: full canary with TraefikService + AnalysisTemplate.
	var canary *k8sCanaryStrategy
	if app.Type == ServiceTypeWorker {
		canary = &k8sCanaryStrategy{
			Steps:                 workerCanarySteps(ri.CanaryPausePercent),
			ScaleDownDelaySeconds: &scaleDownDelay,
		}
	} else {
		canary = &k8sCanaryStrategy{
			ScaleDownDelaySeconds: &scaleDownDelay,
			StableService:         resName + "-stable",
			CanaryService:         resName + "-canary",
			TrafficRouting: &k8sTrafficRouting{
				// F-16 reverted (2026-05-07): use native Argo Rollouts
				// Traefik integration. Per docs/features/traffic-management/traefik.md
				// Traefik v3 (traefik.io API group) is the DEFAULT in
				// Argo Rollouts 1.7+ — no external plugin needed.
				Traefik: &k8sTraefikRouting{
					WeightedTraefikServiceName: resName,
				},
			},
			Steps: canaryStepsForPlan(ri.Plan, canaryAnalysisTemplateFor(ri, app), ri.CanaryPausePercent),
		}
	}

	// #61 — the OLD ReplicaSet must outlive the promotion.
	//
	// DECISION (2026-07-30): LoopRuntime promises a WebSocket GRACEFUL RECONNECTION,
	// not SURVIVAL. Survival would mean a connection outliving the process that
	// owns it, which needs session handoff between pods — an architecture
	// change, not a config value. Promising survival and delivering a severed
	// socket is worse than promising reconnection and delivering it.
	//
	// The teardown budget on a pod is preStop 5s + grace 30s (28a66a5c). This
	// field governs the generation ABOVE that: how long the old ReplicaSet
	// survives once the canary is promoted. Left unset it is whatever the
	// controller defaults to — and an unstated default is not a promise, because
	// nobody can tell whether it may be changed.
	//
	// 60s covers the 35s teardown with margin while staying short enough that
	// the NEXT rollout is not delayed. That matters most on the path nobody
	// plans for: the rollback reached for while a canary is serving errors. A
	// multi-minute window would buy a guarantee LoopRuntime does not make, and charge
	// for it during an incident.
	//
	// Applied to BOTH shapes — a worker has no traffic to weight, but it can
	// hold a long-running job, and the promise should not depend on app type.
	canary.ScaleDownDelaySeconds = intPtr(60)

	return k8sRollout{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "Rollout",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
			Annotations: map[string]string{
				"runtime.getloopscale.com/build-id":   ri.BuildID,
				"runtime.getloopscale.com/release-id": ri.ReleaseID,
				// F-15 (2026-05-07 dogfood gate): sync-wave -1 was originally
				// added per EC-4 migration to make Rollout creation precede
				// legacy Deployment prune. In practice it broke fresh installs:
				// ArgoCD applied Rollout (wave -1) BEFORE Services (default
				// wave 0), Rollout immediately went Degraded (InvalidSpec —
				// stableService not found), and ArgoCD halted before applying
				// the Services. Wave-0-default keeps all resources in one
				// transaction; the Rollout's stableService validation finds
				// the Services after the apply completes.
			},
		},
		Spec: k8sRolloutSpec{
			Replicas:             replicas,
			RevisionHistoryLimit: 5,
			Selector:             k8sLabelSelector{MatchLabels: selectorLabels},
			Template: k8sPodTemplateSpec{
				Metadata: podTemplateMeta(ri, labels),
				Spec:     podSpec,
			},
			Strategy: k8sRolloutStrategy{Canary: canary},
			// progressDeadlineSeconds=300 (5min): when canary pods cannot reach
			// Ready within this window (e.g., readinessProbe /health returning
			// 5xx as in the rollout-bad-health fixture), Argo Rollouts marks
			// status.phase=Degraded. This is the pod-readiness abort path
			// available without Prometheus + AnalysisTemplate (which require
			// pro+ plan and a configured PrometheusAddress).
			//
			// 300s also fits inside the T5.2 E2E spec timeout of 8min.
			// The default 600s would exceed the test budget and cause flakes.
			ProgressDeadlineSeconds: 300,
		},
	}
}

// canaryStepsForPlan returns the canary step sequence for a tenant plan (D2).
// analysisTemplate names the app's AnalysisTemplate, empty when Prometheus is
// not configured; then the Analysis steps are replaced with extra Pause steps
// (still validates via pod health but skips Prometheus probe). pausePercent
// scales every pause (RenderInput.CanaryPausePercent); the steps and weights
// stay the plan's.
//
// Empty plan defaults to "starter" (most conservative — single 50/100 split).
func canaryStepsForPlan(plan, analysisTemplate string, pausePercent int) []k8sCanaryStep {
	pause := func(seconds int) k8sCanaryStep { return pauseStep(seconds, pausePercent) }
	switch plan {
	case "pro":
		steps := []k8sCanaryStep{
			intStep(20),
			pause(30),
		}
		steps = append(steps, analysisOrPause(analysisTemplate, pause(60))...)
		steps = append(steps, intStep(50), pause(30))
		return steps
	case "team", "enterprise":
		steps := []k8sCanaryStep{
			intStep(10),
			pause(30),
		}
		steps = append(steps, analysisOrPause(analysisTemplate, pause(60))...)
		steps = append(steps, intStep(30), pause(30))
		steps = append(steps, intStep(60), pause(30))
		return steps
	default: // "starter" or empty
		return []k8sCanaryStep{
			intStep(50),
			pause(60),
		}
	}
}

// workerCanarySteps returns simple steps for worker apps (no traffic split).
// Argo Rollouts still validates pod health between steps.
func workerCanarySteps(pausePercent int) []k8sCanaryStep {
	return []k8sCanaryStep{
		pauseStep(30, pausePercent),
	}
}

func intStep(weight int) k8sCanaryStep {
	w := weight
	return k8sCanaryStep{SetWeight: &w}
}

// pauseStep is a pause of seconds scaled by percent (zero is 100), rounded up and never
// shorter than one second.
func pauseStep(seconds, percent int) k8sCanaryStep {
	if percent == 0 {
		percent = 100
	}
	scaled := max((seconds*percent+99)/100, 1)
	return k8sCanaryStep{Pause: &k8sCanaryPause{Duration: fmt.Sprintf("%ds", scaled)}}
}

func analysisOrPause(analysisTemplate string, fallback k8sCanaryStep) []k8sCanaryStep {
	if analysisTemplate != "" {
		return []k8sCanaryStep{
			{Analysis: &k8sStepAnalysis{
				Templates: []k8sAnalysisTemplateRef{
					{TemplateName: analysisTemplate},
				},
				Args: []k8sAnalysisArg{},
			}},
		}
	}
	return []k8sCanaryStep{fallback}
}

// canaryAnalysisTemplateName is the name of an app's AnalysisTemplate. Each
// server app has its own: the template queries that app's canary Service, and
// one shared name made every server of a namespace overwrite the others'.
func canaryAnalysisTemplateName(projectID, appName string) string {
	return resourceName(projectID, appName) + "-canary-analysis"
}

// canaryAnalysisTemplateFor is the AnalysisTemplate the app's canary steps
// run, or empty when Prometheus is not configured.
func canaryAnalysisTemplateFor(ri renderScope, app AppManifestInput) string {
	if ri.PrometheusAddress == "" {
		return ""
	}
	return canaryAnalysisTemplateName(ri.ProjectID, app.Name)
}

// buildStableService creates the stable Service for canary traffic split.
// Argo Rollouts manages spec.selector.rollouts-pod-template-hash to mark
// pods as stable. Initial selector matches all rollout pods; the controller
// injects the hash to scope it to the stable revision.
func buildStableService(ri renderScope, app AppManifestInput, port int) k8sService {
	resName := resourceName(ri.ProjectID, app.Name)
	return buildRolloutService(ri, app, resName+"-stable", port)
}

// buildCanaryService creates the canary Service for canary traffic split.
// Same selector as stable; Argo Rollouts injects hash to scope to canary
// revision pods.
func buildCanaryService(ri renderScope, app AppManifestInput, port int) k8sService {
	resName := resourceName(ri.ProjectID, app.Name)
	return buildRolloutService(ri, app, resName+"-canary", port)
}

func buildRolloutService(ri renderScope, app AppManifestInput, svcName string, port int) k8sService {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	selectorLabels := map[string]string{
		"app":                              resName,
		"runtime.getloopscale.com/tenant":  ri.TenantID,
		"runtime.getloopscale.com/project": ri.ProjectID,
	}
	if port == 0 {
		port = DefaultAppPort
	}
	return k8sService{
		APIVersion: "v1",
		Kind:       "Service",
		Metadata: k8sMetadata{
			Name:      svcName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: k8sServiceSpec{
			Selector: selectorLabels,
			Ports: []k8sServicePort{
				{Port: port, TargetPort: port, Protocol: "TCP"},
			},
		},
	}
}

// buildTraefikService creates the TraefikService weighted routing CRD.
// Argo Rollouts modifies /spec/weighted/services/[*].weight at runtime
// during canary steps. ArgoCD must ignore those fields (T2.1).
//
// Initial state: stable=100, canary=0 (no traffic to canary until rollout
// progresses).
func buildTraefikService(ri renderScope, app AppManifestInput, port int) traefikWeightedService {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	if port == 0 {
		port = DefaultAppPort
	}
	return traefikWeightedService{
		APIVersion: "traefik.io/v1alpha1",
		Kind:       "TraefikService",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: traefikWeightedServiceSpec{
			Weighted: traefikWeightedConfig{
				Services: []traefikServiceWeight{
					{Name: resName + "-stable", Port: port, Weight: 100},
					{Name: resName + "-canary", Port: port, Weight: 0},
				},
			},
		},
	}
}

// buildAnalysisTemplate creates the app's AnalysisTemplate (D3). It queries
// the Traefik request rate of the app's canary Service, comparing successful
// responses (non-5xx) against total. No sample is no evidence: an empty
// result (no request series yet) or NaN (series without traffic) satisfies
// neither condition, so the measurement is Inconclusive and the rollout
// pauses; it never promotes. The numerator counts as zero when only error
// series exist, so a canary that answers only with errors scores 0 instead
// of an empty result. failureLimit 0 fails the run at the first measurement
// below 90%. EC-7 fix: consecutiveErrorLimit handles Prometheus outages
// gracefully. Both operands select the canary by its full Traefik service
// name, <namespace>-<service>-<port>@kubernetescrd (the provider names a
// TraefikService backend that way), so another app whose name starts with
// this one's never enters the ratio (#1070).
//
// The caller emits it only when PrometheusAddress is set.
func buildAnalysisTemplate(ri renderScope, app AppManifestInput, port int) analysisTemplate {
	resName := resourceName(ri.ProjectID, app.Name)
	if port == 0 {
		port = DefaultAppPort
	}
	canaryService := fmt.Sprintf("%s-%s-canary-%d@kubernetescrd", ri.ns, resName, port)
	return analysisTemplate{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "AnalysisTemplate",
		Metadata: k8sMetadata{
			Name:      canaryAnalysisTemplateName(ri.ProjectID, app.Name),
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: analysisTemplateSpec{Metrics: []analysisTemplateMetric{canarySuccessRate(ri, canaryService)}},
	}
}

// canarySuccessRate is the metric of a canary's analysis: the share of the requests Traefik
// sent to the service named service that did not answer 5xx. See buildAnalysisTemplate.
func canarySuccessRate(ri renderScope, service string) analysisTemplateMetric {
	return analysisTemplateMetric{
		Name:                  "success-rate",
		Interval:              "30s",
		InitialDelay:          "30s",
		Count:                 3,
		SuccessCondition:      "len(result) > 0 && !isNaN(result[0]) && result[0] >= 0.95",
		FailureCondition:      "len(result) > 0 && !isNaN(result[0]) && result[0] < 0.90",
		FailureLimit:          new(int32), // 0: Rollouts fails the metric when failed > failureLimit
		ConsecutiveErrorLimit: 4,          // EC-7
		Provider: analysisTemplateProvider{
			Prometheus: &analysisPrometheus{
				Address: ri.PrometheusAddress,
				Query: fmt.Sprintf(
					`(sum(rate(traefik_service_requests_total{service="%s",code!~"5.."}[2m])) or vector(0)) / sum(rate(traefik_service_requests_total{service="%s"}[2m]))`,
					service, service,
				),
			},
		},
	}
}

// --- Shared pod template helpers (extracted for DRY between Deployment and Rollout) ---

// buildAppContainer constructs the container spec from app config.
// Shared between buildDeployment (legacy) and buildRollout (progressive).
func buildAppContainer(ri renderScope, app AppManifestInput, port int) k8sContainer {
	healthPath := app.HealthPath
	if healthPath == "" {
		healthPath = DefaultHealthPath
	}
	falseVal := false
	trueVal := true

	container := k8sContainer{
		Name:  app.Name,
		Image: app.ImageRef,
		Resources: k8sResources{
			Requests: k8sResourceList{CPU: ri.cpuRequest(), Memory: ri.memoryRequest(), EphemeralStorage: AppEphemeralStorageRequest},
			Limits:   k8sResourceList{CPU: ri.cpuLimit(), Memory: ri.memoryLimit(), EphemeralStorage: AppEphemeralStorageLimit},
		},
		SecurityContext: &k8sContainerSecurityContext{
			AllowPrivilegeEscalation: &falseVal,
			ReadOnlyRootFilesystem:   &trueVal,
			Capabilities:             &k8sCapabilities{Drop: []string{"ALL"}},
		},
		VolumeMounts: []k8sVolumeMount{
			{Name: "tmp", MountPath: "/tmp"},
		},
	}

	if port > 0 {
		container.Ports = []k8sContainerPort{
			{ContainerPort: port, Protocol: "TCP"},
		}
		container.Env = append(container.Env, k8sEnvVar{
			Name: PortEnvName, Value: fmt.Sprintf("%d", port),
		})
		container.StartupProbe = &k8sProbe{
			HTTPGet:          k8sHTTPGet{Path: healthPath, Port: port},
			PeriodSeconds:    5,
			TimeoutSeconds:   3,
			FailureThreshold: 30,
		}
		container.ReadinessProbe = &k8sProbe{
			HTTPGet:          k8sHTTPGet{Path: healthPath, Port: port},
			PeriodSeconds:    10,
			TimeoutSeconds:   3,
			SuccessThreshold: 1,
			FailureThreshold: 3,
		}
		container.LivenessProbe = &k8sProbe{
			HTTPGet:          k8sHTTPGet{Path: healthPath, Port: port},
			PeriodSeconds:    15,
			TimeoutSeconds:   3,
			SuccessThreshold: 1,
			FailureThreshold: 5,
		}
	}

	if len(app.Env) > 0 {
		keys := make([]string, 0, len(app.Env))
		for k := range app.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			container.Env = append(container.Env, k8sEnvVar{Name: k, Value: app.Env[k]})
		}
	}

	// The Secrets secret sync writes from `loopscale secret set`: the environment's,
	// for a secret set without an app, then the app's, so the app's value wins on a
	// shared key. Both are mounted whether or not the app's configuration declares a
	// secret, because a secret set for the app is delivered either way; mounting only
	// declared ones left every undeclared secret out of the process. An app that
	// declares secrets requires its Secret, and the pod waits for it; otherwise both
	// are optional, so an app with no secret starts.
	if ri.pinSecrets {
		container.EnvFrom = pinnedSecretEnvFrom(ri, app)
		return container
	}
	optional := true
	appSecretOptional := len(app.Secrets) == 0
	container.EnvFrom = []k8sEnvFromSource{
		{SecretRef: k8sSecretRef{Name: naming.UserSecretName(ri.TenantID, ri.ProjectID, ri.Environment, ""), Optional: &optional}},
		{SecretRef: k8sSecretRef{Name: naming.UserSecretName(ri.TenantID, ri.ProjectID, ri.Environment, app.Name)}},
	}
	if appSecretOptional {
		container.EnvFrom[1].SecretRef.Optional = &optional
	}

	return container
}

// buildAppPodSpec constructs the pod spec wrapping a container.
// Shared between buildDeployment (legacy) and buildRollout (progressive).
//
// The pod runs at the PriorityClass of the tenant's plan (getloopscale/loop-runtime#682), so
// under node pressure the scheduler keeps a paid app before a free one. Every cell holds
// every class (infra/helm/tenant-priority-classes). The class is part of the pod template:
// every caller renders with the plan from ResolvePlan, or the next render would move the app
// to another class and restart it.
func buildAppPodSpec(ri renderScope, container k8sContainer) k8sPodSpec {
	falseVal := false
	trueVal := true

	// #61 — close the endpoint-removal race before SIGTERM.
	//
	// Deleting a pod does two things CONCURRENTLY: SIGTERM to the container,
	// and endpoint removal from Services. The second is asynchronous — kube-proxy
	// and Traefik take a moment to observe it — so without a hook the app begins
	// shutting down while new connections are still being routed to it. On a
	// canary step that scales the old ReplicaSet down, that is what severs
	// long-lived connections mid-flight.
	//
	// `terminationGracePeriodSeconds` does NOT address this: it bounds the time
	// AFTER SIGTERM, and the race happens before. The fix is to make the pod wait
	// so endpoint removal wins.
	//
	// preStopDrainSeconds is 5: endpoint propagation is typically 1-3s, so this
	// leaves margin while staying far below the 30s grace period — the sleep and
	// the app's own shutdown share that budget, and a sleep that consumed it
	// would get the app SIGKILLed the instant it finally received SIGTERM.
	//
	// This is the half of #61 that is NOT a product decision: the race harms
	// every rollout, WebSocket or not. How long a WebSocket should be allowed to
	// outlive a deploy — whether LoopRuntime promises survival or reconnection —
	// remains open on that issue.
	const preStopDrainSeconds = 5
	if container.Lifecycle == nil {
		container.Lifecycle = &k8sLifecycle{
			PreStop: &k8sLifecycleHandler{Sleep: &k8sSleepAction{Seconds: preStopDrainSeconds}},
		}
	}
	return k8sPodSpec{
		ServiceAccountName:           AppServiceAccountName,
		AutomountServiceAccountToken: &falseVal,
		PriorityClassName:            apiv1.PlanTier(ri.Plan).PriorityClass().Name,
		SecurityContext: &k8sPodSecurityContext{
			RunAsNonRoot:   &trueVal,
			RunAsUser:      int64Ptr(1000),
			RunAsGroup:     int64Ptr(1000),
			FSGroup:        int64Ptr(1000),
			SeccompProfile: &k8sSeccompProfile{Type: "RuntimeDefault"},
		},
		Volumes: []k8sVolume{
			{Name: "tmp", EmptyDir: &k8sEmptyDir{SizeLimit: AppTmpSizeLimit}},
		},
		Containers:                    []k8sContainer{container},
		TerminationGracePeriodSeconds: 30,
	}
}

// replicasForApp computes the desired replica count, shared with buildDeployment.
//
// HA default per /chaos-test C03 fix (2026-05-14): when no explicit Autoscaling
// or Replicas configured, default to 2 (was 1). Single-replica tenant pods
// fail chaos test C03 (random-tenant-pod-kill) with 0% availability during
// chaos. 2 replicas + tenant PDB sustain chaos via pod-level fail-over.
//
// To opt out (cost-sensitive dev/test): set `apps.<name>.replicas: 1` in
// loopzero.yaml OR set `autoscaling.minReplicas: 1` for HPA-managed apps.
func replicasForApp(app AppManifestInput) int {
	replicas := 2 // HA default — overridable via app.Replicas or Autoscaling
	if app.Autoscaling != nil {
		if isScaleToZero(app.Autoscaling) {
			return 0
		}
		minR := app.Autoscaling.MinReplicas
		if minR < 1 {
			minR = 1
		}
		return minR
	}
	if app.Replicas > 0 {
		return app.Replicas
	}
	return replicas
}

// RenderedReplicas is the replica count app's workload is rendered with, for
// callers that report the scale of a deployed app without rendering it.
func RenderedReplicas(app AppManifestInput) int {
	return replicasForApp(app)
}

// PortEnvName is the variable the platform sets on an app's container to the
// port the app declared.
const PortEnvName = "PORT"

// PlatformEnvNames lists the variables the platform sets on an app's container
// itself. A value set there wins over one loaded from a Secret, so a tenant
// secret of the same name would never reach the app.
func PlatformEnvNames() []string {
	return []string{PortEnvName}
}
