// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

const pausedResponderName = "loop-runtime-paused"

func renderPausedResponder(t *testing.T, set ...string) (dep *appsv1.Deployment, svc *corev1.Service, pdb *policyv1.PodDisruptionBudget, policies []networkingv1.NetworkPolicy) {
	t.Helper()
	args := []string{"--namespace", "cosign-system"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	for _, u := range celltest.HelmTemplate(t, "admission-policies", filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies"), args...) {
		if u.GetLabels()["app.kubernetes.io/name"] != pausedResponderName {
			continue
		}
		var into any
		switch u.GetKind() {
		case "Deployment":
			dep = &appsv1.Deployment{}
			into = dep
		case "Service":
			svc = &corev1.Service{}
			into = svc
		case "PodDisruptionBudget":
			pdb = &policyv1.PodDisruptionBudget{}
			into = pdb
		case "NetworkPolicy":
			policies = append(policies, networkingv1.NetworkPolicy{})
			into = &policies[len(policies)-1]
		default:
			t.Fatalf("the paused responder's template renders a %s %s", u.GetKind(), u.GetName())
		}
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into); err != nil {
			t.Fatal(err)
		}
	}
	return dep, svc, pdb, policies
}

// The chart runs the paused responder as a Deployment of its own, apart from the operator's:
// two pods that survive a voluntary disruption, with no API credentials, answering on a port
// the routers alone may reach through the cell's default deny.
func TestChartServesThePausedPageToTheRoutersOnly(t *testing.T) {
	dep, svc, pdb, policies := renderPausedResponder(t, "pausedResponder.enabled=true", "pausedResponder.image.tag=test")
	if dep == nil || svc == nil || pdb == nil {
		t.Fatalf("the chart renders Deployment %v, Service %v and PodDisruptionBudget %v, want all three", dep != nil, svc != nil, pdb != nil)
	}
	if dep.Namespace != "loop-runtime-system" || svc.Namespace != dep.Namespace || svc.Name != "loop-runtime-paused" {
		t.Fatalf("the responder runs as %s/%s behind %s/%s, want loop-runtime-system/loop-runtime-paused", dep.Namespace, dep.Name, svc.Namespace, svc.Name)
	}
	pod := dep.Spec.Template.Spec
	cfg, err := loadConfig(pod.Containers[0].Args)
	if err != nil || cfg.controller != ControllerPausedResponder {
		t.Fatalf("the chart's arguments %v load as %q: %v", pod.Containers[0].Args, cfg.controller, err)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("the responder's pods mount a ServiceAccount token: it reads no API and must hold no credentials")
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas < 2 {
		t.Fatalf("the responder runs %v replicas, want at least two", dep.Spec.Replicas)
	}
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() < 1 || pdb.Spec.MinAvailable.IntValue() >= int(*dep.Spec.Replicas) {
		t.Fatalf("the budget keeps %v of %d pods, want at least one and fewer than all", pdb.Spec.MinAvailable, *dep.Spec.Replicas)
	}
	podLabels := labels.Set(dep.Spec.Template.Labels)
	if sel, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector); err != nil || !sel.Matches(podLabels) {
		t.Fatalf("the budget does not select the responder's pods: %v", err)
	}
	if !labels.SelectorFromSet(svc.Spec.Selector).Matches(podLabels) || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].TargetPort != intstr.FromString("http") {
		t.Fatalf("the Service selects %v and targets %v, want the responder's pods on port http", svc.Spec.Selector, svc.Spec.Ports)
	}
	if p := pod.Containers[0].ReadinessProbe; p == nil || p.HTTPGet == nil || p.HTTPGet.Path != "/readyz" {
		t.Fatal("the responder's pods have no readiness probe on /readyz: a pod that stopped serving would stay in the Service")
	}
	if sc := pod.Containers[0].SecurityContext; sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Fatal("the responder's container may write its root file system or escalate")
	}

	// Who may reach the pods: the routers, on the paused page's port, and nothing else.
	var froms []networkingv1.NetworkPolicyIngressRule
	for _, np := range policies {
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil {
			t.Fatal(err)
		}
		if np.Namespace != dep.Namespace || !sel.Matches(podLabels) {
			continue
		}
		froms = append(froms, np.Spec.Ingress...)
	}
	if len(froms) == 0 {
		t.Fatal("no NetworkPolicy of the chart lets the routers reach the responder")
	}
	for _, rule := range froms {
		if len(rule.From) == 0 {
			t.Fatalf("an ingress rule admits every source: %+v", rule)
		}
		for _, peer := range rule.From {
			if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "traefik" || peer.PodSelector == nil {
				t.Fatalf("an ingress rule admits %+v, want the router pods of namespace traefik only", peer)
			}
		}
		if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || *rule.Ports[0].Port != intstr.FromString("http") {
			t.Fatalf("an ingress rule admits ports %+v, want the paused page's port only", rule.Ports)
		}
	}
}

// Disabled, the template renders nothing.
func TestChartRendersNoPausedResponderUnlessEnabled(t *testing.T) {
	if dep, svc, pdb, policies := renderPausedResponder(t); dep != nil || svc != nil || pdb != nil || len(policies) > 0 {
		t.Fatal("the paused responder renders while disabled")
	}
}
