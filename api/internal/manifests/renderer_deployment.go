// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// podBuildIDAnnotation stamps the pod template with the build it was rendered
// for.
//
// A workload controller starts new pods only when the pod template changes. A
// redeploy of the same commit delivers the same image digest, so without the
// stamp it changed nothing: no pod restarted, and a secret set since the last
// deploy (read through envFrom at process start) never reached the app.
//
// The build id, and not the release id: a release's manifests are rendered
// again when a custom domain or the scale changes, with the same build, and
// those renders must not restart the app.
const podBuildIDAnnotation = "runtime.getloopscale.com/build-id"

// podTemplateMeta is the metadata of an app's pod template.
func podTemplateMeta(ri renderScope, labels map[string]string) k8sPodMeta {
	meta := k8sPodMeta{Labels: labels}
	if ri.BuildID != "" {
		meta.Annotations = map[string]string{podBuildIDAnnotation: ri.BuildID}
	}
	return meta
}

// buildDeployment creates a Deployment resource for an app.
func buildDeployment(ri renderScope, app AppManifestInput, port int) k8sDeployment {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	// Selector must use the project-scoped `app` label so two projects with
	// an app of the same name never share pods (Achado #17).
	selectorLabels := map[string]string{
		"app":                              resName,
		"runtime.getloopscale.com/tenant":  ri.TenantID,
		"runtime.getloopscale.com/project": ri.ProjectID,
	}

	// The container, pod spec and replica decision are the ones the Rollout
	// uses: this is the incident-rollback path, and it must ship the same pod.
	podSpec := buildAppPodSpec(ri, buildAppContainer(ri, app, port))

	return k8sDeployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
			Annotations: map[string]string{
				"runtime.getloopscale.com/build-id":   ri.BuildID,
				"runtime.getloopscale.com/release-id": ri.ReleaseID,
			},
		},
		Spec: k8sDeploymentSpec{
			Replicas:                deploymentReplicas(ri, app),
			ProgressDeadlineSeconds: 210,
			MinReadySeconds:         10,
			Strategy: &k8sDeployStrategy{
				Type: "RollingUpdate",
				RollingUpdate: &k8sRollingUpdate{
					MaxUnavailable: 0,
					MaxSurge:       1,
				},
			},
			Selector: k8sLabelSelector{MatchLabels: selectorLabels},
			Template: k8sPodTemplateSpec{
				Metadata: podTemplateMeta(ri, labels),
				Spec:     podSpec,
			},
		},
	}
}

// buildHPA creates the HorizontalPodAutoscaler of an autoscaled Rollout under progressive
// delivery (maybeAutoscaler). Without progressive delivery KEDA derives the only HPA.
func buildHPA(ri renderScope, app AppManifestInput) k8sHPA {
	ns := ri.ns
	labels := commonLabels(ri, app)

	as := app.Autoscaling
	minR := as.MinReplicas
	if minR < 1 {
		minR = 1
	}
	maxR := as.MaxReplicas
	if maxR < 1 {
		maxR = 3
	}
	targetCPU := as.TargetCPU
	if targetCPU < 1 {
		targetCPU = 80
	}

	resName := resourceName(ri.ProjectID, app.Name)
	metrics := []k8sMetricSpec{utilizationMetric("cpu", targetCPU)}
	if as.TargetMemory > 0 {
		metrics = append(metrics, utilizationMetric("memory", as.TargetMemory))
	}
	return k8sHPA{
		APIVersion: "autoscaling/v2",
		Kind:       "HorizontalPodAutoscaler",
		Metadata: k8sMetadata{
			Name:      resName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: k8sHPASpec{
			ScaleTargetRef: k8sScaleTargetRef{
				APIVersion: "argoproj.io/v1alpha1",
				Kind:       "Rollout",
				Name:       resName,
			},
			MinReplicas: minR,
			MaxReplicas: maxR,
			Metrics:     metrics,
		},
	}
}

// utilizationMetric is an HPA resource metric that targets an average
// utilization, in percent of the pods' request for that resource.
func utilizationMetric(resource string, percent int) k8sMetricSpec {
	return k8sMetricSpec{
		Type: "Resource",
		Resource: k8sMetricTarget{
			Name:   resource,
			Target: k8sMetricTargetSpec{Type: "Utilization", AverageUtilization: percent},
		},
	}
}

// deploymentReplicas is the replica count a Deployment is rendered with: none with the
// permanent scale chain, where the app's canonical ScaledObject alone scales it, and
// replicasForApp otherwise.
func deploymentReplicas(ri renderScope, app AppManifestInput) *int {
	if ri.PermanentScaleChain {
		return nil
	}
	n := replicasForApp(app)
	return &n
}

// buildScaledObject creates the canonical KEDA ScaledObject of an autoscaled app: every mode
// without progressive delivery, and scale to zero with it (maybeAutoscaler). KEDA derives the
// HPA from it; the renderer emits no other.
//
// The minimum is 0 to scale to zero, and otherwise the configured minimum, at least 1. The
// cooldown only applies on the way to zero, so it is set only then.
func buildScaledObject(ri renderScope, app AppManifestInput) kedaScaledObject {
	as := app.Autoscaling
	maxR := as.MaxReplicas
	if maxR < 1 {
		maxR = 3
	}
	minR := as.MinReplicas
	if minR < 1 {
		minR = 1
	}
	if isScaleToZero(as) {
		minR = 0
	}
	targetCPU := as.TargetCPU
	if targetCPU < 1 {
		targetCPU = 80
	}
	cooldown := 0
	if minR == 0 {
		cooldown = as.CooldownPeriod
		if cooldown < 1 {
			cooldown = 300
		}
	}

	resName := resourceName(ri.ProjectID, app.Name)

	// argo-rollouts-progressive-delivery-plan T3.1 — KEDA ScaledObject must
	// reference Rollout (kind+apiVersion) when progressive delivery is on.
	// Without explicit kind, KEDA defaults to Deployment which doesn't exist
	// in the progressive-delivery rendering.
	scaleTarget := kedaScaleTargetRef{Name: resName}
	if ri.ProgressiveDelivery {
		scaleTarget.Kind = "Rollout"
		scaleTarget.APIVersion = "argoproj.io/v1alpha1"
	}

	// EC-5 fix: when progressive delivery is on, ScaledObject takes ownership
	// of HPA scaling AFTER the Rollout finishes its canary steps. The
	// transfer-hpa-ownership annotation lets KEDA assume the HPA that Argo
	// Rollouts creates internally for the Rollout, instead of generating a
	// new conflicting HPA.
	annotations := map[string]string{}
	if ri.ProgressiveDelivery {
		annotations["scaledobject.keda.sh/transfer-hpa-ownership"] = "true"
	}
	// The pause: KEDA holds the workload at zero and keeps the bounds, which the resume finds
	// as they were.
	if ri.Paused {
		annotations[cellapi.PausedReplicasAnnotation] = cellapi.PausedReplicas
	}

	triggers := []kedaTrigger{utilizationTrigger("cpu", targetCPU)}
	if as.TargetMemory > 0 {
		triggers = append(triggers, utilizationTrigger("memory", as.TargetMemory))
	}
	if receivesInterceptorRoute(app) {
		// The HTTP trigger: the add-on's scaler counts the requests of the app's
		// InterceptorRoute, and a request held at zero activates it.
		triggers = append(triggers, kedaTrigger{
			Type: "external-push",
			Metadata: map[string]string{
				"scalerAddress":    kedaHTTPScalerAddress,
				"interceptorRoute": InterceptorRouteName(ri.ProjectID, app.Name),
			},
		})
	}

	return kedaScaledObject{
		APIVersion: "keda.sh/v1alpha1",
		Kind:       "ScaledObject",
		Metadata: k8sMetadata{
			Name:        ScaledObjectName(ri.ProjectID, app.Name),
			Namespace:   ri.ns,
			Labels:      commonLabels(ri, app),
			Annotations: annotations,
		},
		Spec: kedaScaledObjectSpec{
			ScaleTargetRef:  scaleTarget,
			MinReplicaCount: minR,
			MaxReplicaCount: maxR,
			CooldownPeriod:  cooldown,
			PollingInterval: 30,
			Triggers:        triggers,
		},
	}
}

// utilizationTrigger is a KEDA resource trigger on an average utilization, in
// percent of the pods' request for that resource. The metric type is the trigger's
// metricType: KEDA 2.18 removed metadata.type, and 2.21.2 refuses to build a scaler
// that sets it (pkg/scalers/cpu_memory_scaler.go).
func utilizationTrigger(resource string, percent int) kedaTrigger {
	return kedaTrigger{
		Type:       resource,
		MetricType: "Utilization",
		Metadata:   map[string]string{"value": fmt.Sprintf("%d", percent)},
	}
}

// The InterceptorRoute of an app that scales to zero (keda-add-ons-http 0.16.1).
const (
	// interceptorConcurrencyTarget is the concurrent requests per replica the HTTP trigger
	// aims at, the add-on's own default before InterceptorRoute (targetPendingRequests 100).
	interceptorConcurrencyTarget = 100
	// interceptorMaxPendingRequests bounds the requests one interceptor replica holds for a
	// route while its app has no ready endpoint; past it a request gets 503 at once instead
	// of piling up in the interceptor's memory (128Mi limit, infra/helm/keda-http-addon).
	// The add-on's default is unbounded.
	interceptorMaxPendingRequests int32 = 500
	// kedaHTTPScalerAddress is the add-on's external scaler, release keda-http-addon in
	// namespace keda (infra/helmfile/cell.helmfile.yaml.gotmpl), Service
	// <chart>-external-scaler on its gRPC port 9090 (chart keda-add-ons-http 0.16).
	kedaHTTPScalerAddress = "keda-add-ons-http-external-scaler.keda:9090"
)

// InterceptorRouteName is the name of the InterceptorRoute of an app that scales to zero. The
// add-on counts its requests under this name and the ScaledObject's trigger names it.
func InterceptorRouteName(project, app string) string {
	return resourceName(project, app)
}

// RouteHeaderValue is the value of RouteHeader that selects the InterceptorRoute name in
// namespace: unique in the cluster, and checkable by the admission policy against the
// namespace of the request.
func RouteHeaderValue(namespace, name string) string { return namespace + "/" + name }

func buildInterceptorRoute(ri renderScope, app AppManifestInput) kedaInterceptorRoute {
	port := app.Port
	if port == 0 {
		port = DefaultAppPort
	}
	resName := resourceName(ri.ProjectID, app.Name)
	// With progressive delivery the app's Service is <name>-stable (argo-rollouts plan EC-1).
	serviceName := resName
	if ri.ProgressiveDelivery {
		serviceName = resName + "-stable"
	}
	healthPath := app.HealthPath
	if healthPath == "" {
		healthPath = DefaultHealthPath
	}
	// The interceptor matches a static route against the request's path alone, as a prefix by
	// segment, and "/" matches every path (keda-add-ons-http 0.16.1, pkg/routing/match.go,
	// MatchAnyPath). So the static route takes the health check's path without its query, and
	// a health check of "/" gets none: it would answer every request while the app is at zero,
	// and nothing would wake it. That health check wakes the app instead.
	if i := strings.IndexAny(healthPath, "?#"); i >= 0 {
		healthPath = healthPath[:i]
	}
	var staticRoutes []kedaRouteStaticRule
	if healthPath != "" && healthPath != "/" {
		staticRoutes = []kedaRouteStaticRule{{
			Rules:        []kedaRoutingRule{{Paths: []kedaRoutePath{{Value: healthPath}}}},
			Response:     kedaRouteStaticBody{StatusCode: 200, Headers: map[string]string{"X-LoopScale-Scaled-To-Zero": "true"}},
			ResponseMode: "WhenUnavailable",
		}}
	}
	routeName := InterceptorRouteName(ri.ProjectID, app.Name)
	route := RouteHeaderValue(ri.ns, routeName)
	maxPending := interceptorMaxPendingRequests
	return kedaInterceptorRoute{
		APIVersion: "http.keda.sh/v1beta1",
		Kind:       "InterceptorRoute",
		Metadata: k8sMetadata{
			Name:      routeName,
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: kedaInterceptorRouteSpec{
			Target:    kedaRouteTarget{Service: serviceName, Port: port},
			ColdStart: &kedaRouteColdStart{MaxPendingRequests: &maxPending, Overflow: "Reject"},
			// No hosts: the interceptor takes the route header alone, which the edge wrote
			// after Traefik matched the host, so the route never grows with the domains and no
			// client-controlled value picks the app.
			Rules:         []kedaRoutingRule{{Headers: []kedaHeaderMatch{{Name: RouteHeader, Value: &route}}}},
			ScalingMetric: kedaRouteScaling{Concurrency: &kedaRouteTargetValue{TargetValue: interceptorConcurrencyTarget}},
			StaticRoutes:  staticRoutes,
		},
	}
}

// buildPDB creates a PodDisruptionBudget for an app.
func buildPDB(ri renderScope, app AppManifestInput) k8sPDB {
	ns := ri.ns
	labels := commonLabels(ri, app)
	resName := resourceName(ri.ProjectID, app.Name)
	selectorLabels := map[string]string{
		"app":                              resName,
		"runtime.getloopscale.com/tenant":  ri.TenantID,
		"runtime.getloopscale.com/project": ri.ProjectID,
	}

	return k8sPDB{
		APIVersion: "policy/v1",
		Kind:       "PodDisruptionBudget",
		Metadata: k8sMetadata{
			Name:      resName + "-pdb",
			Namespace: ns,
			Labels:    labels,
		},
		Spec: k8sPDBSpec{
			MaxUnavailable:             1,
			UnhealthyPodEvictionPolicy: "AlwaysAllow",
			Selector:                   k8sLabelSelector{MatchLabels: selectorLabels},
		},
	}
}
