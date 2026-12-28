// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package runnetkind

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/runpolicy"
)

// runGateHost is the name a run's pod dials the gate by. The run controller writes it on the
// pod as a host alias of the gate Service's ClusterIP, so the pod resolves it without DNS.
const runGateHost = "loop-runtime-run-gate.loop-runtime-system.svc"

// netPod is a pod of the backend image in ns: a server on port when get is empty, else a
// probe of get. aliases go to the pod's host aliases.
func netPod(ns, name string, labels map[string]string, port int32, get string, aliases []corev1.HostAlias, image string) *corev1.Pod {
	no, yes := false, true
	args := []string{fmt.Sprintf("-listen=0.0.0.0:%d", port)}
	restart := corev1.RestartPolicyAlways
	if get != "" {
		args = []string{"-get=" + get, "-want=200"}
		restart = corev1.RestartPolicyNever
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy: restart,
			HostAliases:   aliases,
			Containers: []corev1.Container{{
				Name: "net", Image: image, ImagePullPolicy: corev1.PullNever, Args: args,
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
}

// reach runs a probe of url from ns, with the gate's host alias, and returns its outcome
// (answered, answeredOther or unreached).
func reach(t *testing.T, ns, name, url string, aliases []corev1.HostAlias) int {
	t.Helper()
	ctx := context.Background()
	pod := netPod(ns, name, map[string]string{runLabel: runID}, 0, url, aliases, backendImage(t))
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatalf("probe %s/%s: %v", ns, name, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			t.Fatal(err)
		}
		for _, c := range pod.Status.ContainerStatuses {
			if c.State.Terminated != nil {
				switch c.State.Terminated.ExitCode {
				case 0:
					return answered
				case 2:
					return unreached
				default:
					return answeredOther
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe %s/%s did not end within 90s (%s)", ns, name, pod.Status.Phase)
		}
		time.Sleep(time.Second)
	}
}

// A run's pod, under the policies of its namespace (runpolicy.Desired), reaches the run gate
// through the gate Service's ClusterIP and nothing else: not a pod of the gate's namespace
// without the gate's label, not a pod with that label in another namespace, not a pod of its
// own namespace, not the cluster DNS, not the API server; and no pod outside reaches it. Each
// refusal is checked first from a namespace without policies, where the same probe gets
// through, so a refusal is the policy's and not a probe that could never connect.
func TestARunPodReachesOnlyTheRunGate(t *testing.T) {
	requireEgressEnforced(t)
	ctx := context.Background()
	image := backendImage(t)
	runNS, openNS, otherNS := "run-net-"+runID, "run-open-"+runID, "run-other-"+runID
	for _, name := range []string{runNS, openNS, otherNS} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{runLabel: runID}}}); err != nil {
			t.Fatal(err)
		}
	}
	gateLabels := map[string]string{"app.kubernetes.io/name": runpolicy.RunGateAppName, runLabel: runID}
	servers := []*corev1.Pod{
		netPod(platformNamespace, "run-gate-"+runID, gateLabels, runpolicy.RunGatePort, "", nil, image),
		netPod(platformNamespace, "run-gate-decoy-"+runID, map[string]string{runLabel: runID}, runpolicy.RunGatePort, "", nil, image),
		netPod(otherNS, "run-gate-elsewhere", gateLabels, runpolicy.RunGatePort, "", nil, image),
		netPod(runNS, "run-neighbour", map[string]string{runLabel: runID}, runpolicy.RunGatePort, "", nil, image),
	}
	for _, p := range servers {
		if err := admin.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), p) })
	}
	gateService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: "run-gate-" + runID, Labels: map[string]string{runLabel: runID}},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": runpolicy.RunGateAppName, runLabel: runID},
			Ports:    []corev1.ServicePort{{Port: runpolicy.RunGatePort, TargetPort: intstr.FromInt32(runpolicy.RunGatePort)}},
		},
	}
	if err := admin.Create(ctx, gateService); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), gateService) })
	ips := map[string]string{}
	for _, p := range servers {
		ips[p.Namespace+"/"+p.Name] = readyPod(t, p.Namespace, p.Name).Status.PodIP
	}
	at := func(ip string) string {
		return "http://" + net.JoinHostPort(ip, fmt.Sprint(runpolicy.RunGatePort)) + "/"
	}
	aliases := []corev1.HostAlias{{IP: gateService.Spec.ClusterIP, Hostnames: []string{runGateHost}}}
	gateURL := "http://" + net.JoinHostPort(runGateHost, fmt.Sprint(runpolicy.RunGatePort)) + "/"
	var apiServer corev1.Service
	if err := admin.Get(ctx, client.ObjectKey{Namespace: "default", Name: "kubernetes"}, &apiServer); err != nil {
		t.Fatal(err)
	}
	refused := []struct{ what, url string }{
		{"a pod of the gate's namespace without the gate's label", at(ips[platformNamespace+"/run-gate-decoy-"+runID])},
		{"a pod with the gate's label in another namespace", at(ips[otherNS+"/run-gate-elsewhere"])},
		{"a pod of its own namespace", at(ips[runNS+"/run-neighbour"])},
		{"the gate by its cluster DNS name", "http://" + net.JoinHostPort(gateService.Name+"."+platformNamespace+".svc.cluster.local", fmt.Sprint(runpolicy.RunGatePort)) + "/"},
		{"the API server", "http://" + net.JoinHostPort(apiServer.Spec.ClusterIP, "443") + "/"},
	}
	// The same probes from a namespace without policies get an answer: the pods serve and the
	// names resolve. The neighbour is left out here: the policies of its namespace refuse it
	// every ingress.
	for i, r := range refused {
		if r.what == "a pod of its own namespace" {
			continue
		}
		if got := reach(t, openNS, fmt.Sprintf("open-%d", i), r.url, aliases); got == unreached {
			t.Fatalf("from a namespace without policies, %s (%s) is unreached: the test cannot tell a refusal from a dead target", r.what, r.url)
		}
	}
	if reach(t, openNS, "open-gate", gateURL, aliases) != answered {
		t.Fatalf("from a namespace without policies, the gate at %s does not answer", gateURL)
	}
	if reach(t, runNS, "before-policies", at(ips[platformNamespace+"/run-gate-decoy-"+runID]), aliases) == unreached {
		t.Fatalf("before its policies, the run namespace already cannot reach the decoy")
	}

	for _, np := range runpolicy.Desired(runNS) {
		if err := admin.Create(ctx, &np); err != nil {
			t.Fatal(err)
		}
	}
	// What the API server stored, with its defaults, is still exactly what a run needs.
	if err := runpolicy.Verify(ctx, admin, runNS); err != nil {
		t.Fatalf("Verify on the policies as the API server stored them: %v", err)
	}
	// The CNI applies the policies within seconds: wait until the decoy is refused.
	for i := 0; ; i++ {
		if reach(t, runNS, fmt.Sprintf("enforced-%d", i), at(ips[platformNamespace+"/run-gate-decoy-"+runID]), aliases) == unreached {
			break
		}
		if i == 5 {
			t.Fatal("the run namespace still reaches the decoy under its policies: the run's policies do not hold the namespace's egress")
		}
		time.Sleep(5 * time.Second)
	}
	if got := reach(t, runNS, "gate", gateURL, aliases); got != answered {
		t.Errorf("the run's pod did not reach the gate at %s through its ClusterIP (outcome %d)", gateURL, got)
	}
	for i, r := range refused {
		if got := reach(t, runNS, fmt.Sprintf("refused-%d", i), r.url, aliases); got != unreached {
			t.Errorf("the run's pod reached %s at %s (outcome %d)", r.what, r.url, got)
		}
	}
	if got := reach(t, openNS, "ingress", at(ips[runNS+"/run-neighbour"]), aliases); got != unreached {
		t.Errorf("a pod of another namespace reached a pod of the run namespace (outcome %d)", got)
	}

	// One more policy, however narrow, widens the reach: the namespace no longer verifies.
	tcp := corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	extra := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: "allow-dns"},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &dns}}}},
		},
	}
	if err := admin.Create(ctx, extra); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if err := runpolicy.Verify(ctx, admin, runNS); !errors.Is(err, runpolicy.ErrPolicyDrift) {
		t.Fatalf("Verify with an extra policy: %v, want ErrPolicyDrift", err)
	}
}
