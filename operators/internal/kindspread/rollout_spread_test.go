// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package kindspread checks where the scheduler puts the pods of the cell's replicated
// admission servers (charts/loop-runtime-admission-policies: the barrier and the paused
// responder) through rollouts, on a kind cluster of three schedulable nodes in three zones
// (infra/tests/kind/spread/kind.yaml). The chart's own Deployments and disruption budgets are
// applied; only their containers become pause containers, which leaves every field the
// scheduler and the Deployment controller read as the chart writes it.
package kindspread

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"
)

const (
	namespace = "loop-runtime-system"
	zoneLabel = "topology.kubernetes.io/zone"
	// pauseImage runs in place of the servers: it serves nothing and needs nothing. Pinned by
	// the index digest registry.k8s.io served for 3.10 on 2026-12-29.
	pauseImage = "registry.k8s.io/pause:3.10@sha256:ee6521f290b2168b6e0935a181d4cff9be1ac3f505666ef0e3c98fae8199917a"
	// rolloutTimeout bounds one rollout: three pods that start at once take seconds, so a
	// rollout still going after it is one that cannot finish.
	rolloutTimeout = 3 * time.Minute
	// nodesTimeout bounds the wait for the workers to be ready and untainted.
	nodesTimeout = 3 * time.Minute
)

func ready(n corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// chartObjects renders the chart with the barrier and the paused responder on, in the
// namespace the cell helmfile installs it to, and returns its Deployments and disruption
// budgets.
func chartObjects(t *testing.T) ([]appsv1.Deployment, []policyv1.PodDisruptionBudget) {
	t.Helper()
	cmd := exec.Command("helm", "template", "admission-policies",
		filepath.Join(repoRoot(t), "charts", "loop-runtime-admission-policies"),
		"--namespace", "cosign-system",
		"--set", "cellBarrier.enabled=true", "--set", "cellBarrier.image.tag=kind",
		"--set", "pausedResponder.enabled=true", "--set", "pausedResponder.image.tag=kind")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	var deployments []appsv1.Deployment
	var budgets []policyv1.PodDisruptionBudget
	for _, doc := range strings.Split(string(out), "\n---") {
		var head metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatalf("a rendered document: %v", err)
		}
		switch head.Kind {
		case "Deployment":
			var d appsv1.Deployment
			if err := yaml.UnmarshalStrict([]byte(doc), &d); err != nil {
				t.Fatalf("a rendered Deployment: %v", err)
			}
			deployments = append(deployments, d)
		case "PodDisruptionBudget":
			var b policyv1.PodDisruptionBudget
			if err := yaml.UnmarshalStrict([]byte(doc), &b); err != nil {
				t.Fatalf("a rendered PodDisruptionBudget: %v", err)
			}
			budgets = append(budgets, b)
		}
	}
	return deployments, budgets
}

// withPauseContainers keeps the pod spec the scheduler and the controllers read (replicas,
// strategy, spread, affinity, tolerations, priority, the requests) and runs pause in place of
// the server, which would need its certificates and its API.
func withPauseContainers(d appsv1.Deployment) appsv1.Deployment {
	spec := &d.Spec.Template.Spec
	var requests corev1.ResourceList
	if len(spec.Containers) > 0 {
		requests = spec.Containers[0].Resources.Requests
	}
	spec.Containers = []corev1.Container{{
		Name:            "pause",
		Image:           pauseImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Resources:       corev1.ResourceRequirements{Requests: requests},
	}}
	spec.InitContainers = nil
	spec.Volumes = nil
	spec.ServiceAccountName = ""
	automount := false
	spec.AutomountServiceAccountToken = &automount
	d.ResourceVersion = ""
	return d
}

type cluster struct {
	client kubernetes.Interface
	nodes  map[string]string // schedulable node name to zone
}

func connect(t *testing.T, ctx context.Context) cluster {
	t.Helper()
	cfg, err := config.GetConfig()
	if err != nil {
		t.Fatalf("the kind cluster's kubeconfig: %v", err)
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// kind create returns once the control plane is ready; the workers join after it, and a
	// worker keeps the not-ready taint until its network is up.
	var nodes map[string]string
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, nodesTimeout, true, func(ctx context.Context) (bool, error) {
		list, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		nodes = map[string]string{}
		zones := map[string]bool{}
		for _, n := range list.Items {
			if len(n.Spec.Taints) > 0 || !ready(n) {
				continue
			}
			nodes[n.Name] = n.Labels[zoneLabel]
			zones[n.Labels[zoneLabel]] = true
		}
		return len(nodes) == 3 && len(zones) == 3 && !zones[""], nil
	})
	if err != nil {
		t.Fatalf("the test needs three schedulable nodes in three zones (infra/tests/kind/spread/kind.yaml), the cluster has %v after %s: %v", nodes, nodesTimeout, err)
	}
	return cluster{client: c, nodes: nodes}
}

// fill takes most of one node's CPU with a pod of its own. The scheduler's scoring then
// prefers the other two nodes, so a pod lands on the filled node only where the chart's
// constraints leave it no other: without that, a placement that is wrong some of the time
// would pass a run by luck.
func (c cluster) fill(t *testing.T, ctx context.Context) string {
	t.Helper()
	var filled string
	for name := range c.nodes {
		if filled == "" || name < filled {
			filled = name
		}
	}
	node, err := c.client.CoreV1().Nodes().Get(ctx, filled, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cpu := node.Status.Allocatable.Cpu().MilliValue() * 6 / 10
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "filler", Namespace: namespace},
		Spec: corev1.PodSpec{
			NodeName: filled,
			Containers: []corev1.Container{{
				Name: "pause", Image: pauseImage, ImagePullPolicy: corev1.PullIfNotPresent,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: *resource.NewMilliQuantity(cpu, resource.DecimalSI),
				}},
			}},
		},
	}
	if _, err := c.client.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the filler pod: %v", err)
	}
	return filled
}

// settled waits for the rollout of d to end and returns its pods: the Deployment's
// generation observed, every replica updated and available, and no pod of an older revision
// left, terminating or not.
func (c cluster) settled(t *testing.T, ctx context.Context, name string) []corev1.Pod {
	t.Helper()
	var pods []corev1.Pod
	var last string
	err := wait.PollUntilContextTimeout(ctx, time.Second, rolloutTimeout, true, func(ctx context.Context) (bool, error) {
		d, err := c.client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		want := *d.Spec.Replicas
		s := d.Status
		last = fmt.Sprintf("observed %d of %d, %d updated, %d available, %d in all", s.ObservedGeneration, d.Generation, s.UpdatedReplicas, s.AvailableReplicas, s.Replicas)
		if s.ObservedGeneration < d.Generation || s.UpdatedReplicas != want || s.AvailableReplicas != want || s.Replicas != want {
			return false, nil
		}
		list, err := c.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(d.Spec.Selector.MatchLabels).String(),
		})
		if err != nil {
			return false, err
		}
		pods = list.Items
		last += fmt.Sprintf(", %d pods", len(pods))
		return int32(len(pods)) == want, nil
	})
	if err != nil {
		t.Fatalf("the rollout of %s did not end within %s (%s): %v", name, rolloutTimeout, last, err)
	}
	return pods
}

// spread fails the test when two pods of one Deployment share a node or a zone.
func (c cluster) spread(t *testing.T, name, when string, pods []corev1.Pod) {
	t.Helper()
	nodes := map[string][]string{}
	zones := map[string][]string{}
	for _, p := range pods {
		nodes[p.Spec.NodeName] = append(nodes[p.Spec.NodeName], p.Name)
		zone := c.nodes[p.Spec.NodeName]
		zones[zone] = append(zones[zone], p.Name)
	}
	if len(nodes) != len(pods) || len(zones) != len(pods) {
		t.Errorf("%s, %s: %d pods on nodes %v, in zones %v; want each on a node and in a zone of its own", name, when, len(pods), nodes, zones)
	}
}

// A rollout of the barrier or the paused responder ends with each pod on a node and in a
// zone of its own, rollout after rollout, and never stops halfway (#1889). On the staging
// cell-1 of 6ca6ddc two of the barrier's three pods ended on one node: the spread counted the
// pods of the old ReplicaSet too, which the rollout then removed.
func TestARolloutLeavesEachPodOnANodeAndInAZoneOfItsOwn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	c := connect(t, ctx)
	if _, err := c.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the namespace: %v", err)
	}
	filled := c.fill(t, ctx)
	t.Logf("node %s is filled", filled)

	deployments, budgets := chartObjects(t)
	if len(deployments) != 2 || len(budgets) != 2 {
		t.Fatalf("the chart renders %d Deployments and %d disruption budgets, want the barrier's and the paused responder's", len(deployments), len(budgets))
	}
	for _, b := range budgets {
		b.ResourceVersion = ""
		if _, err := c.client.PolicyV1().PodDisruptionBudgets(namespace).Create(ctx, &b, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the disruption budget %s: %v", b.Name, err)
		}
	}
	for _, d := range deployments {
		d := withPauseContainers(d)
		if _, err := c.client.AppsV1().Deployments(namespace).Create(ctx, &d, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the Deployment %s: %v", d.Name, err)
		}
	}
	for _, d := range deployments {
		c.spread(t, d.Name, "after the install", c.settled(t, ctx, d.Name))
	}

	for rollout := 1; rollout <= 2; rollout++ {
		for _, d := range deployments {
			patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kindspread/rollout":"%d"}}}}}`, rollout)
			if _, err := c.client.AppsV1().Deployments(namespace).Patch(ctx, d.Name, "application/strategic-merge-patch+json", []byte(patch), metav1.PatchOptions{}); err != nil {
				t.Fatalf("rollout %d of %s: %v", rollout, d.Name, err)
			}
		}
		for _, d := range deployments {
			c.spread(t, d.Name, fmt.Sprintf("after rollout %d", rollout), c.settled(t, ctx, d.Name))
		}
	}
}

func TestMain(m *testing.M) {
	if _, err := exec.LookPath("helm"); err != nil {
		fmt.Fprintln(os.Stderr, "kindspread needs helm on PATH (infra/tools/tools.lock)")
		os.Exit(1)
	}
	os.Exit(m.Run())
}
