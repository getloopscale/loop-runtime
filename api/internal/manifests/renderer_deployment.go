// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"fmt"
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
			Replicas:                replicasForApp(app),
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
// percent of the pods' request for that resource.
func utilizationTrigger(resource string, percent int) kedaTrigger {
	return kedaTrigger{
		Type:     resource,
		Metadata: map[string]string{"type": "Utilization", "value": fmt.Sprintf("%d", percent)},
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

// ErrInterceptorRouteHostLimit refuses a render whose app has more hosts than one
// InterceptorRoute holds: the CRD of add-on 0.16.1 takes at most interceptorRouteMaxRules
// rules of interceptorRouteMaxHostsPerRule hosts each.
var ErrInterceptorRouteHostLimit = errors.New("more hosts than an InterceptorRoute holds")

// The size limits the InterceptorRoute CRD of add-on 0.16.1 validates (spec.rules maxItems
// and spec.rules[].hosts maxItems).
const (
	interceptorRouteMaxRules        = 16
	interceptorRouteMaxHostsPerRule = 16
)

// MaxCustomDomainsPerApp is the most custom domains an app can have: its InterceptorRoute holds
// them and the app's own host. The API refuses the domain past it when it is added; the render
// refuses more as a second line (ErrInterceptorRouteHostLimit).
const MaxCustomDomainsPerApp = interceptorRouteMaxRules*interceptorRouteMaxHostsPerRule - 1

// interceptorRouteRules spreads hosts over rules of at most interceptorRouteMaxHostsPerRule
// hosts, each one full before the next starts. The rules match any path.
func interceptorRouteRules(appName string, hosts []string) ([]kedaRoutingRule, error) {
	if limit := interceptorRouteMaxRules * interceptorRouteMaxHostsPerRule; len(hosts) > limit {
		return nil, fmt.Errorf("%w: app %q has %d hosts and one InterceptorRoute holds %d", ErrInterceptorRouteHostLimit, appName, len(hosts), limit)
	}
	var rules []kedaRoutingRule
	for start := 0; start < len(hosts); start += interceptorRouteMaxHostsPerRule {
		end := min(start+interceptorRouteMaxHostsPerRule, len(hosts))
		rules = append(rules, kedaRoutingRule{Hosts: hosts[start:end]})
	}
	return rules, nil
}

// buildInterceptorRoute routes the hosts of a server that scales to zero through the
// interceptor, which holds a request while the app has no ready endpoint and counts it for
// the external-push trigger of the canonical ScaledObject. The health path answers from the
// interceptor while the app is at zero, so a health check from outside does not wake it.
func buildInterceptorRoute(ri renderScope, app AppManifestInput) (kedaInterceptorRoute, error) {
	port := app.Port
	if port == 0 {
		port = DefaultAppPort
	}
	hosts := []string{appHostname(ri.TenantID, ri.ProjectID, app.Name, ri.Environment, ri.BaseDomain)}
	for _, cd := range app.CustomDomains {
		hosts = append(hosts, cd.Domain)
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
	rules, err := interceptorRouteRules(app.Name, hosts)
	if err != nil {
		return kedaInterceptorRoute{}, err
	}
	maxPending := interceptorMaxPendingRequests
	return kedaInterceptorRoute{
		APIVersion: "http.keda.sh/v1beta1",
		Kind:       "InterceptorRoute",
		Metadata: k8sMetadata{
			Name:      InterceptorRouteName(ri.ProjectID, app.Name),
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: kedaInterceptorRouteSpec{
			Target:        kedaRouteTarget{Service: serviceName, Port: port},
			ColdStart:     &kedaRouteColdStart{MaxPendingRequests: &maxPending, Overflow: "Reject"},
			Rules:         rules,
			ScalingMetric: kedaRouteScaling{Concurrency: &kedaRouteTargetValue{TargetValue: interceptorConcurrencyTarget}},
			StaticRoutes: []kedaRouteStaticRule{{
				Rules:        []kedaRoutingRule{{Paths: []kedaRoutePath{{Value: healthPath}}}},
				Response:     kedaRouteStaticBody{StatusCode: 200, Headers: map[string]string{"X-LoopScale-Scaled-To-Zero": "true"}},
				ResponseMode: "WhenUnavailable",
			}},
		},
	}, nil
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
