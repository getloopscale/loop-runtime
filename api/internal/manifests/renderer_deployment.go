// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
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

// buildHTTPScaledObject creates a KEDA HTTP Add-on interceptor for cold start.
// Only called for server/frontend apps with scale-to-zero (workers don't receive HTTP).
func buildHTTPScaledObject(ri renderScope, app AppManifestInput) kedaHTTPScaledObject {
	maxR := app.Autoscaling.MaxReplicas
	if maxR < 1 {
		maxR = 3
	}
	port := app.Port
	if port == 0 {
		port = DefaultAppPort
	}

	// Collect all hostnames: auto-generated + custom domains
	hosts := []string{appHostname(ri.TenantID, ri.ProjectID, app.Name, ri.Environment, ri.BaseDomain)}
	for _, cd := range app.CustomDomains {
		hosts = append(hosts, cd.Domain)
	}

	cooldown := app.Autoscaling.CooldownPeriod
	if cooldown < 1 {
		cooldown = 300
	}

	resName := resourceName(ri.ProjectID, app.Name)
	// argo-rollouts-progressive-delivery-plan T3.1 / EC-1 — when progressive
	// delivery is enabled, the canonical app Service no longer exists (replaced
	// by -stable / -canary). HTTPScaledObject must point its Service field at
	// the -stable Service so the interceptor proxies to running pods. The
	// Name (Rollout target) stays the same.
	serviceName := resName
	if ri.ProgressiveDelivery {
		serviceName = resName + "-stable"
	}
	return kedaHTTPScaledObject{
		APIVersion: "http.keda.sh/v1alpha1",
		Kind:       "HTTPScaledObject",
		Metadata: k8sMetadata{
			Name:      resName + "-httpso",
			Namespace: ri.ns,
			Labels:    commonLabels(ri, app),
		},
		Spec: kedaHTTPScaledObjectSpec{
			Hosts:                 hosts,
			TargetPendingRequests: 100,
			ScaleTargetRef: kedaHTTPScaleTargetRef{
				Name:    resName,
				Service: serviceName,
				Port:    port,
			},
			Replicas:        &kedaHTTPReplicas{Min: 0, Max: maxR},
			ScaledownPeriod: cooldown,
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
