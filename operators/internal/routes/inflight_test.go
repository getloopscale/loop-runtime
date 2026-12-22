// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// serving is a cell where the routes moved from srv-r1 to srv-r2 and every replica installed the
// move: only what is still in flight to srv-r1's pods holds it. srv-r1 selects the pods
// labelled backend=srv-r1; inflight is what each pod's sidecar reports, by pod name, and a pod
// missing from it does not answer.
func serving(t *testing.T, pods ...*corev1.Pod) (*cell, roots.Root, map[string]int64) {
	t.Helper()
	c := newCell(t, ingressRoute(appNamespace, "app", ref("srv-r2")))
	c.installed["traefik-a"] = installing("srv-r2")
	c.installed["traefik-b"] = installing("srv-r2")
	ctx := context.Background()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "srv-r1", UID: types.UID("uid-srv-r1")},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"backend": "srv-r1"}},
	}
	if _, err := c.routers.Kube.CoreV1().Services(appNamespace).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range pods {
		if _, err := c.routers.Kube.CoreV1().Pods(p.Namespace).Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	inflight := map[string]int64{}
	c.routers.InFlight = func(_ context.Context, pod corev1.Pod) (int64, error) {
		n, ok := inflight[pod.Name]
		if !ok {
			return 0, errors.New("connection refused")
		}
		return n, nil
	}
	root := r1
	root.UID = svc.UID
	return c, root, inflight
}

func appPod(name, backend, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: name, Labels: map[string]string{"backend": backend}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

// A request still in flight on a pod of srv-r1 (a websocket the routers opened before they
// dropped srv-r1) holds it: deleting srv-r1 and its pods would cut the request.
func TestRequestInFlightOnAPodOfTheRootIsStillRouted(t *testing.T) {
	c, root, inflight := serving(t, appPod("r1-a", "srv-r1", "10.1.0.1"), appPod("r1-b", "srv-r1", "10.1.0.2"))
	inflight["r1-a"], inflight["r1-b"] = 0, 1
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-b has 1 requests in flight")
	inflight["r1-b"] = 0
	if err := c.routers.Drained(context.Background(), appNamespace, root); err != nil {
		t.Fatalf("srv-r1 once nothing is in flight on its pods: %v", err)
	}
}

// A pod of srv-r1 that is terminating still finishes what it serves.
func TestTerminatingPodOfTheRootCountsItsRequests(t *testing.T) {
	leaving := appPod("r1-a", "srv-r1", "10.1.0.1")
	now := metav1.NewTime(time.Now())
	leaving.DeletionTimestamp = &now
	leaving.Finalizers = []string{"example.com/hold"}
	c, root, inflight := serving(t, leaving)
	inflight["r1-a"] = 2
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-a has 2 requests in flight")
}

// A pod of srv-r1 that does not report its requests in flight may be serving some.
func TestPodThatDoesNotReportItsRequestsIsNotDrained(t *testing.T) {
	c, root, _ := serving(t, appPod("r1-a", "srv-r1", "10.1.0.1"))
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-a did not report its requests in flight")
}

// Only srv-r1's pods are read: a request on another revision's pod does not hold srv-r1, and a
// pod with no address yet serves nothing.
func TestOnlyThePodsOfTheRootAreRead(t *testing.T) {
	c, root, inflight := serving(t, appPod("r1-a", "srv-r1", "10.1.0.1"), appPod("r1-new", "srv-r1", ""), appPod("r2-a", "srv-r2", "10.1.0.3"))
	inflight["r1-a"], inflight["r2-a"] = 0, 5
	if err := c.routers.Drained(context.Background(), appNamespace, root); err != nil {
		t.Fatalf("another revision's requests held srv-r1: %v", err)
	}
}

// The selector read must be srv-r1's own: a Service of the same name with another UID is
// another object, and a Service with no selector names no pods the check could read.
func TestServiceThatIsNotTheRootsOwnIsNotDrained(t *testing.T) {
	c, root, _ := serving(t)
	other := root
	other.UID = "uid-of-an-earlier-srv-r1"
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, other), "Service app/srv-r1 is not the root")

	svcs := c.routers.Kube.CoreV1().Services(appNamespace)
	svc, err := svcs.Get(context.Background(), "srv-r1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Spec.Selector = nil
	if _, err := svcs.Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "Service app/srv-r1 selects no pods")
}

// A root whose Service was never created (its preparation was abandoned) served nothing.
func TestRootThatWasNeverCreatedHasNothingInFlight(t *testing.T) {
	c, _, _ := serving(t)
	if err := c.routers.Drained(context.Background(), appNamespace, roots.Root{Name: "srv-r9", Version: "v1", Resource: "services", State: roots.StatePreparing}); err != nil {
		t.Fatalf("a root that was never created: %v", err)
	}
}
