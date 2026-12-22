// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// backendImage is the backend app (backend/main.go), which install.sh builds, loads into the node
// and names in KIND_BACKEND_IMAGE. Pods run it with PullNever: it is never pulled.
func backendImage(t *testing.T) string {
	t.Helper()
	ref := os.Getenv("KIND_BACKEND_IMAGE")
	if ref == "" {
		t.Fatal("KIND_BACKEND_IMAGE is not set: run infra/tests/kind/operator-apply/install.sh first")
	}
	return ref
}

// websecure is where kind.yaml publishes Traefik's websecure entry point on the runner.
const websecure = "127.0.0.1:30443"

// pinnedImage is repository at the tag and digest images.lock pins for it.
func pinnedImage(t *testing.T, repository string) string {
	t.Helper()
	lock := filepath.Join(celltest.RepoRoot(), "infra", "tests", "kind", "operator-apply", "images.lock")
	f, err := os.Open(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 3 && fields[0] == repository {
			return repository + ":" + fields[1] + "@" + fields[2]
		}
	}
	t.Fatalf("%s pins no image for %s", lock, repository)
	return ""
}

// hostOf is the host ingressRoute(…, host, …) matches.
func hostOf(host string) string { return host + "-" + runID + ".example" }

// tlsTo is the client side of Traefik's websecure entry point for host, whose certificate is
// Traefik's default one.
func tlsTo(host string) *tls.Config {
	return &tls.Config{ServerName: hostOf(host), InsecureSkipVerify: true} //nolint:gosec // Traefik's self-signed default certificate in kind
}

// served is an environment whose routes lead to Service roots, each a backend pod behind the
// in-flight sidecar.
type served struct {
	env, ns string
	w       *barrier.Writer
	rs      *roots.Store
	reader  routes.Routers
	routers []corev1.Pod
}

func serve(t *testing.T, prefix string) *served {
	t.Helper()
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	s := &served{reader: routes.Routers{Kube: kube, Dynamic: dyn, Config: adminCfg, Namespace: routerNamespace, Selector: routerSelector, Port: routerAPIPort}}
	list, err := kube.CoreV1().Pods(routerNamespace).List(ctx, metav1.ListOptions{LabelSelector: routerSelector})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil {
			s.routers = append(s.routers, p)
		}
	}
	s.env = prefix + "-" + runID
	if s.ns, err = namespace(ctx, prefix, s.env); err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, s.env, 1, s.ns); err != nil {
		t.Fatal(err)
	}
	s.w = &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: s.env, Generation: 1}
	s.rs = &roots.Store{Writes: writes(), Drained: s.reader.Drained}
	if err := s.rs.Open(ctx, s.env, s.ns); err != nil {
		t.Fatal(err)
	}
	return s
}

// revision prepares, readies and confirms revision rev, whose Service root is a backend pod.
func (s *served) revision(t *testing.T, rev int64, content string) string {
	t.Helper()
	ctx := context.Background()
	snapshot, fresh, err := s.rs.Prepare(ctx, s.env, 1, rev, []roots.Component{{Name: "srv", Content: content, GVR: services}})
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range fresh {
		svc := backend(t, s.w, s.ns, root.Name)
		if err := s.rs.Ready(ctx, s.env, root.Name, svc.GetUID()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rs.Confirm(ctx, s.env, 1, rev); err != nil {
		t.Fatal(err)
	}
	return snapshot["srv"]
}

// route writes route, or moves it to the Service to when it exists.
func (s *served) route(t *testing.T, route *unstructured.Unstructured, to string) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
		if _, err := s.w.Create(ctx, route); err != nil {
			t.Fatalf("IngressRoute %s: %v", route.GetName(), err)
		}
		return
	}
	list, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	list[0].(map[string]any)["services"] = []any{map[string]any{"name": to, "port": int64(80)}}
	if err := unstructured.SetNestedSlice(route.Object, list, "spec", "routes"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.w.Update(ctx, route); err != nil {
		t.Fatalf("IngressRoute %s to %s: %v", route.GetName(), to, err)
	}
}

// inFlight is what the sidecar of pod counts.
func (s *served) inFlight(t *testing.T, pod corev1.Pod) int64 {
	t.Helper()
	n, err := s.reader.SidecarInFlight(context.Background(), pod)
	if err != nil {
		t.Fatalf("the sidecar of %s does not report its requests in flight: %v", pod.Name, err)
	}
	return n
}

// dialWebsocket opens a websocket to /ws of host through Traefik, retrying while the routers
// load the route.
func dialWebsocket(t *testing.T, host string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{
		TLSClientConfig:  tlsTo(host),
		HandshakeTimeout: 5 * time.Second,
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
	}
	deadline := time.Now().Add(time.Minute)
	for {
		conn, resp, err := dialer.Dial("wss://"+hostOf(host)+"/ws", nil)
		if err == nil {
			return conn
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("no websocket to %s within a minute: %v", hostOf(host), err)
		}
		time.Sleep(time.Second)
	}
}

// echo sends one text message on conn and wants it back.
func echo(t *testing.T, conn *websocket.Conn, msg string) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
		t.Fatalf("send %q on the websocket: %v", msg, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, got, err := conn.ReadMessage()
	if err != nil || kind != websocket.TextMessage || string(got) != msg {
		t.Fatalf("the websocket answered %q (type %d, %v), want the echo of %q", got, kind, err, msg)
	}
}

// A websocket the routers opened to srv-r1 before the routes moved to srv-r2 counts as a
// request in flight on srv-r1's pod for its whole life, idle or not, and holds srv-r1's
// retirement after every router dropped srv-r1. Once the client closes it, srv-r1 is retired.
// The websocket is never cut: it echoes after the move and closes normally.
func TestRetirementWaitsForRequestsInFlight(t *testing.T) {
	ctx := context.Background()
	s := serve(t, "inflight")
	r1 := s.revision(t, 1, "a")
	r2 := s.revision(t, 2, "b")
	app := ingressRoute(s.ns, "app", "inflight", r1)
	s.route(t, app, r1)
	settle(t, s.w)
	waitInstalls(t, s.reader, s.ns, r1, true, s.routers...)

	conn := dialWebsocket(t, "inflight")
	defer func() { _ = conn.Close() }()
	echo(t, conn, "opened")
	p1, p2 := readyPod(t, s.ns, r1), readyPod(t, s.ns, r2)
	// The websocket counts while it idles and while it carries messages.
	for i, step := range []func(){
		func() {},
		func() { time.Sleep(5 * time.Second) },
		func() { echo(t, conn, "busy") },
		func() { time.Sleep(5 * time.Second) },
	} {
		step()
		if n := s.inFlight(t, p1); n != 1 {
			t.Fatalf("step %d: the sidecar of %s counts %d requests in flight with one websocket open, want 1", i, r1, n)
		}
	}
	if n := s.inFlight(t, p2); n != 0 {
		t.Fatalf("the sidecar of %s counts %d requests in flight, want 0: nothing was sent to it", r2, n)
	}

	s.route(t, app, r2)
	settle(t, s.w)
	waitInstalls(t, s.reader, s.ns, r1, false, s.routers...)
	waitInstalls(t, s.reader, s.ns, r2, true, s.routers...)
	echo(t, conn, "after the move")

	_, err := s.rs.PlanRetire(ctx, s.env, 1, r1)
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), p1.Name+" has 1 requests in flight") {
		t.Fatalf("the retirement of %s was decided while a websocket to it is open: %v", r1, err)
	}

	if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(5*time.Second)); err != nil {
		t.Fatalf("close the websocket: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("the websocket ended with %v, want the backend's normal close: it was cut", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		plan, err := s.rs.PlanRetire(ctx, s.env, 1, r1)
		if err == nil {
			if err := s.rs.CommitRetire(ctx, plan); err != nil {
				t.Fatalf("the retirement of %s: %v", r1, err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not retirable 30 seconds after its last websocket closed: %v", r1, err)
		}
		time.Sleep(time.Second)
	}
}

// The sidecar carries what the apps the routes reach speak, through Traefik: HTTP/1.1, h2c
// (a route with scheme h2c), server-sent events flushed one by one, and websocket messages.
func TestSidecarCarriesTheProtocols(t *testing.T) {
	s := serve(t, "protocols")
	r1 := s.revision(t, 1, "a")
	plain := ingressRoute(s.ns, "plain", "protocols", r1)
	h2c := ingressRoute(s.ns, "h2c", "protocols-h2c", r1)
	list, _, _ := unstructured.NestedSlice(h2c.Object, "spec", "routes")
	list[0].(map[string]any)["services"] = []any{map[string]any{"name": r1, "port": int64(80), "scheme": "h2c"}}
	if err := unstructured.SetNestedSlice(h2c.Object, list, "spec", "routes"); err != nil {
		t.Fatal(err)
	}
	s.route(t, plain, r1)
	s.route(t, h2c, r1)
	settle(t, s.w)
	waitInstalls(t, s.reader, s.ns, r1, true, s.routers...)

	get := func(host, path string) *http.Response {
		t.Helper()
		c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: tlsTo(host), ForceAttemptHTTP2: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, websecure)
			},
		}}
		deadline := time.Now().Add(time.Minute)
		for {
			resp, err := c.Get("https://" + hostOf(host) + path)
			if err == nil && resp.StatusCode == http.StatusOK {
				return resp
			}
			if err == nil {
				_ = resp.Body.Close()
				err = fmt.Errorf("status %s", resp.Status)
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s%s through Traefik and the sidecar: %v", hostOf(host), path, err)
			}
			time.Sleep(time.Second)
		}
	}
	// The app answers with the protocol that reached it: the sidecar keeps the one Traefik spoke.
	for host, proto := range map[string]string{"protocols": "HTTP/1.1", "protocols-h2c": "HTTP/2.0"} {
		resp := get(host, "/")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if got := resp.Header.Get("X-Proto"); got != proto {
			t.Errorf("%s: the app was reached in %q through the sidecar, want %s", host, got, proto)
		}
	}

	resp := get("protocols", "/sse")
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	var arrivals []time.Time
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") {
			arrivals = append(arrivals, time.Now())
		}
	}
	if len(arrivals) != 5 {
		t.Fatalf("%d server-sent events arrived, want 5", len(arrivals))
	}
	for i := 1; i < len(arrivals); i++ {
		// The app sends one every 200 ms; a proxy that buffers the stream delivers them together.
		if gap := arrivals[i].Sub(arrivals[i-1]); gap < 100*time.Millisecond {
			t.Fatalf("server-sent event %d arrived %s after the one before: the stream was buffered", i, gap)
		}
	}

	conn := dialWebsocket(t, "protocols")
	defer func() { _ = conn.Close() }()
	for _, msg := range []string{"one", "two", strings.Repeat("x", 70000)} {
		echo(t, conn, msg)
	}
}

// The outcomes of a probe pod (backend -get).
const (
	answered      = iota // the GET got the status it wanted
	answeredOther        // the GET got an answer, with another status
	unreached            // the GET got no answer: refused, reset or timed out
)

// probePod runs the backend image as a probe pod in ns, labelled podLabels, that GETs url and
// wants status; it returns the probe's outcome.
func probePod(t *testing.T, ns, name string, podLabels map[string]string, url string, status int) int {
	t.Helper()
	ctx := context.Background()
	no, yes := false, true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: podLabels},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "probe", Image: backendImage(t), ImagePullPolicy: corev1.PullNever,
				Args: []string{"-get=" + url, fmt.Sprintf("-want=%d", status)},
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatalf("probe %s/%s: %v", ns, name, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			t.Fatal(err)
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			for _, c := range pod.Status.ContainerStatuses {
				if c.State.Terminated != nil {
					return int(c.State.Terminated.ExitCode)
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe %s/%s did not end within 90s (%s)", ns, name, pod.Status.Phase)
		}
		time.Sleep(time.Second)
	}
}

// readyPod waits until pod ns/name is ready and returns it.
func readyPod(t *testing.T, ns, name string) corev1.Pod {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pod := &corev1.Pod{}
		if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, pod); err != nil {
			t.Fatal(err)
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue && pod.Status.PodIP != "" {
				return *pod
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s/%s is not ready within 2 minutes", ns, name)
		}
		time.Sleep(time.Second)
	}
}

// In a namespace that denies ingress, SidecarStatsPolicy lets the operator's pods, and only
// them, reach the sidecars' stats port, and only that port; the stats port answers the stats
// and nothing else of the admin. A pod of another namespace with the operator's labels, or of
// the operator's namespace without them, is refused.
func TestOnlyTheOperatorReadsTheSidecarStats(t *testing.T) {
	ctx := context.Background()
	s := serve(t, "stats")
	r1 := s.revision(t, 1, "a")
	pod := readyPod(t, s.ns, r1)
	operatorLabels := map[string]string{"app.kubernetes.io/name": "loop-runtime-delivery-operator"}
	readers, others := "stats-reader-"+runID, "stats-other-"+runID
	for _, name := range []string{readers, others} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{runLabel: runID}}}); err != nil {
			t.Fatal(err)
		}
	}
	denyAll := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: "deny-all"},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}},
	}
	statsPolicy, err := routes.SidecarStatsPolicy(s.ns, readers, operatorLabels)
	if err != nil {
		t.Fatal(err)
	}
	for _, np := range []client.Object{denyAll, statsPolicy} {
		if err := admin.Create(ctx, np); err != nil {
			t.Fatal(err)
		}
	}
	stats := fmt.Sprintf("http://%s/stats/prometheus", net.JoinHostPort(pod.Status.PodIP, fmt.Sprint(routes.SidecarStatsPort)))

	// The CNI enforces the policies: an unlabelled pod of the operator's namespace is refused.
	for i := 0; ; i++ {
		if probePod(t, readers, fmt.Sprintf("unlabelled-%d", i), nil, stats, 200) == unreached {
			break
		}
		if i == 5 {
			t.Fatalf("a pod of %s without the operator's labels still reads %s: the cell does not enforce NetworkPolicy", readers, stats)
		}
		time.Sleep(5 * time.Second)
	}
	if got := probePod(t, others, "operator-elsewhere", operatorLabels, stats, 200); got != unreached {
		t.Errorf("a pod with the operator's labels in %s reached %s (outcome %d)", others, stats, got)
	}
	if probePod(t, readers, "operator-stats", operatorLabels, stats, 200) != answered {
		t.Errorf("the operator's pod did not read %s", stats)
	}
	app := fmt.Sprintf("http://%s/", net.JoinHostPort(pod.Status.PodIP, "8080"))
	if got := probePod(t, readers, "operator-app", operatorLabels, app, 200); got != unreached {
		t.Errorf("the operator's pod reached the app at %s: the policy admits more than the stats port", app)
	}
	adminURL := fmt.Sprintf("http://%s/config_dump", net.JoinHostPort(pod.Status.PodIP, fmt.Sprint(routes.SidecarStatsPort)))
	if probePod(t, readers, "operator-admin", operatorLabels, adminURL, 404) != answered {
		t.Errorf("the stats port did not answer 404 to %s: the admin is reachable from the pod network", adminURL)
	}
}
