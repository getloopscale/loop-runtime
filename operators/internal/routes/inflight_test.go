// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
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
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"backend": "srv-r1"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString(routes.SidecarPortName)}},
		},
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

// appPod is a pod of the backend's Service whose app runs behind the in-flight sidecar.
func appPod(name, backend, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: name, Labels: map[string]string{"backend": backend}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{mustSidecar(nil, "envoy@sha256:0", 8080, 8081)},
			Containers:     []corev1.Container{{Name: "app", Image: "app@sha256:0"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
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

// Only srv-r1's pods are read: a request on another revision's pod does not hold srv-r1.
func TestOnlyThePodsOfTheRootAreRead(t *testing.T) {
	c, root, inflight := serving(t, appPod("r1-a", "srv-r1", "10.1.0.1"), appPod("r2-a", "srv-r2", "10.1.0.3"))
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

// A pod of srv-r1 with no address cannot be read, so what it serves cannot be told.
func TestPodWithoutAnAddressIsNotDrained(t *testing.T) {
	c, root, inflight := serving(t, appPod("r1-a", "srv-r1", ""))
	inflight["r1-a"] = 0
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-a has no address")
}

// sidecarPod is a pod at 127.0.0.1 whose in-flight sidecar's stats port is the port of stats.
func sidecarPod(t *testing.T, stats *httptest.Server) corev1.Pod {
	t.Helper()
	_, port, err := net.SplitHostPort(stats.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := mustSidecar(t, "envoy@sha256:0", 8080, 8081)
	for i := range sidecar.Ports {
		if sidecar.Ports[i].Name == routes.SidecarStatsPortName {
			sidecar.Ports[i].ContainerPort = int32(n)
		}
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "r1-a"},
		Spec:       corev1.PodSpec{InitContainers: []corev1.Container{sidecar}, Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}
}

// The operator reads the count from the sidecar's stats port, at the pod's address and the
// port the sidecar names, with one GET of the stats path filtered to the gauge.
func TestSidecarIsReadAtThePodsAddress(t *testing.T) {
	var got *http.Request
	stats := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = io.WriteString(w, "# TYPE envoy_http_downstream_rq_active gauge\n"+
			`envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="stats"} 1`+"\n"+
			`envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="app"} 3`+"\n")
	}))
	defer stats.Close()
	n, err := routes.Routers{}.SidecarInFlight(context.Background(), sidecarPod(t, stats))
	if err != nil || n != 3 {
		t.Fatalf("SidecarInFlight = %d, %v; want 3", n, err)
	}
	if got.Method != http.MethodGet || got.URL.Path != routes.SidecarStatsPath || got.URL.Query().Get("filter") != `^http\.app\.downstream_rq_active$` {
		t.Fatalf("the sidecar was read with %s %s", got.Method, got.URL)
	}
}

// A sidecar that cannot be read leaves the count unknown: no sidecar port, an error status, a
// body without the gauge, and a stats port that never answers all fail, the last within
// SidecarReadTimeout.
func TestSidecarThatCannotBeReadIsAnError(t *testing.T) {
	answer := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
	}
	// Every body but the last carries a valid gauge, so each case fails for its own reason.
	gauge := `envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="app"} 0` + "\n"
	notFound := answer(http.StatusNotFound, gauge)
	defer notFound.Close()
	garbled := answer(http.StatusOK, "envoy_http_downstream_rq_active_total 9\n")
	defer garbled.Close()
	release := make(chan struct{})
	// It answers a valid zero, too late: a read with no deadline takes it for idle.
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-release:
		case <-time.After(routes.SidecarReadTimeout + 3*time.Second):
			_, _ = io.WriteString(w, gauge)
		}
	}))
	defer stalled.Close()
	defer close(release)

	noSidecar := sidecarPod(t, notFound)
	noSidecar.Spec.InitContainers = nil
	for name, pod := range map[string]corev1.Pod{
		"no sidecar":    noSidecar,
		"error status":  sidecarPod(t, notFound),
		"no gauge":      sidecarPod(t, garbled),
		"never answers": sidecarPod(t, stalled),
	} {
		start := time.Now()
		n, err := routes.Routers{}.SidecarInFlight(context.Background(), pod)
		if err == nil {
			t.Errorf("%s: read %d requests in flight, want an error", name, n)
		}
		if took := time.Since(start); took > routes.SidecarReadTimeout+2*time.Second {
			t.Errorf("%s: the read took %s, past SidecarReadTimeout", name, took)
		}
	}
}

// Traffic that reaches the app without the sidecar is not counted, so a root whose Service can
// send it that way is not drained: a Service port that targets a number, or a port name that a
// container other than the sidecar also holds.
func TestServiceThatBypassesTheSidecarIsNotDrained(t *testing.T) {
	c, root, inflight := serving(t, appPod("r1-a", "srv-r1", "10.1.0.1"))
	inflight["r1-a"] = 0
	svcs := c.routers.Kube.CoreV1().Services(appNamespace)
	svc, err := svcs.Get(context.Background(), "srv-r1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: "direct", Port: 81, TargetPort: intstr.FromInt32(8081)})
	if _, err := svcs.Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "port direct of Service app/srv-r1 does not target the sidecar")
}

func TestPodWhoseAppHoldsTheSidecarsPortNameIsNotDrained(t *testing.T) {
	shadow := appPod("r1-a", "srv-r1", "10.1.0.1")
	shadow.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: routes.SidecarPortName, ContainerPort: 8081}}
	c, root, inflight := serving(t, shadow)
	inflight["r1-a"] = 0
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-a does not route port http through the sidecar")
}

// The sidecar's own ports are not free for the app: a sidecar that would share one is refused.
func TestSidecarRefusesThePortsItHolds(t *testing.T) {
	for _, ports := range [][2]int32{{8080, routes.SidecarStatsPort}, {8080, 9901}, {routes.SidecarStatsPort, 8081}, {8080, 8080}} {
		if _, err := routes.NewSidecar("envoy@sha256:0", ports[0], ports[1]); err == nil {
			t.Errorf("a sidecar on %d in front of an app on %d was built", ports[0], ports[1])
		}
	}
	if _, err := routes.NewSidecar("envoy@sha256:0", 8080, 8081); err != nil {
		t.Errorf("a sidecar on 8080 in front of an app on 8081: %v", err)
	}
}

// mustSidecar is the in-flight sidecar of NewSidecar; t nil panics on an error.
func mustSidecar(t testing.TB, image string, listen, appPort int32) corev1.Container {
	c, err := routes.NewSidecar(image, listen, appPort)
	if err != nil {
		if t == nil {
			panic(err)
		}
		t.Fatal(err)
	}
	return c
}

// The port name the Service targets must be where the sidecar listens: a sidecar that declares
// http on the app's port sends the Service straight to the app.
func TestSidecarWhosePortIsNotItsListenerIsNotDrained(t *testing.T) {
	misnamed := appPod("r1-a", "srv-r1", "10.1.0.1")
	for i := range misnamed.Spec.InitContainers[0].Ports {
		if misnamed.Spec.InitContainers[0].Ports[i].Name == routes.SidecarPortName {
			misnamed.Spec.InitContainers[0].Ports[i].ContainerPort = 8081
		}
	}
	c, root, inflight := serving(t, misnamed)
	inflight["r1-a"] = 0
	notDrained(t, c.routers.Drained(context.Background(), appNamespace, root), "pod app/r1-a does not route port http through the sidecar")
}

// A stats port that redirects is not followed: the count must be the pod's own.
func TestSidecarThatRedirectsIsAnError(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="app"} 0`+"\n")
	}))
	defer other.Close()
	redirect := httptest.NewServer(http.RedirectHandler(other.URL+routes.SidecarStatsPath, http.StatusFound))
	defer redirect.Close()
	if n, err := (routes.Routers{}).SidecarInFlight(context.Background(), sidecarPod(t, redirect)); err == nil {
		t.Fatalf("the count of another stats port was taken: %d", n)
	}
}

// The stats policy names the operator's pods: no labels would admit every pod of its namespace.
func TestStatsPolicyNeedsTheOperatorsLabels(t *testing.T) {
	for _, labels := range []map[string]string{nil, {}} {
		if _, err := routes.SidecarStatsPolicy(appNamespace, "loop-runtime-system", labels); err == nil {
			t.Errorf("a stats policy for the pods labelled %v was built", labels)
		}
	}
}
