// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// A host moves from one IngressRoute to another as the cell moves it to a new routes root: the
// new IngressRoute is written, and the old one is deleted right after, with no wait for any
// router to install the new one. Every router replica answers the host without a gap: each
// request, sent on a new connection while the swap runs, is answered 200 by the old backend
// or the new one, never 404 or anything else. That holds because Traefik builds each
// configuration from one snapshot of its provider, in the order the API server sent the
// events, so a replica goes from the old route to the new one and never to none. The model of
// the cell's design (formal/delivery/ApplyDesign.tla, DeleteStaleRoute with GStaleRouteFirst)
// takes that as given; this test checks it. The swap runs twice, so the name of the new
// IngressRoute sorts after the old one's once and before it once. Last, the other order, the
// old IngressRoute deleted before the new one is written, shows the traffic catches a gap.
func TestARouteSwapUnderTrafficLeavesNoRouterWithoutTheHost(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	list, err := kube.CoreV1().Pods(routerNamespace).List(ctx, metav1.ListOptions{LabelSelector: routerSelector + ",!" + heldLabel})
	if err != nil {
		t.Fatal(err)
	}
	var routers []corev1.Pod
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil && p.Status.PodIP != "" {
			routers = append(routers, p)
		}
	}
	if len(routers) < 2 {
		t.Fatalf("the cell runs %d router pods, want at least the two of the chart", len(routers))
	}

	env := "swap-" + runID
	ns, err := namespace(ctx, "swap", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}
	rs := &roots.Store{Writes: writes(), Drained: operatorRouters(t).Drained}
	if err := rs.Open(ctx, env, ns); err != nil {
		t.Fatal(err)
	}
	revision := func(rev int64, content string) string {
		t.Helper()
		snapshot, fresh, err := rs.Prepare(ctx, env, 1, rev, []roots.Component{{Name: "srv", Content: content, GVR: services}})
		if err != nil {
			t.Fatal(err)
		}
		for _, root := range fresh {
			svc := backend(t, w, ns, root.Name)
			if err := rs.Ready(ctx, env, root.Name, svc.GetUID()); err != nil {
				t.Fatal(err)
			}
		}
		if err := rs.Confirm(ctx, env, 1, rev); err != nil {
			t.Fatal(err)
		}
		return snapshot["srv"]
	}
	host := "swap-" + runID + ".example"
	limit := cellRateLimit(t)

	backends := []string{revision(1, "a"), revision(2, "b"), revision(3, "c")}
	// The new IngressRoute's name sorts after the old one's (b after a), then before it (a
	// after b): equal rules have equal priorities, and Traefik orders those by name.
	names := []string{"route-a", "route-b", "route-a2"}
	old := ingressRoute(ns, names[0], "swap", backends[0])
	if _, err := w.Create(ctx, old); err != nil {
		t.Fatalf("IngressRoute %s: %v", old.GetName(), err)
	}
	settle(t, w)
	waitAnswered(t, routers, host, backends[0], limit)

	for i := 1; i < len(backends); i++ {
		traffic := startTraffic(t, routers, host, limit)
		// The traffic reaches every router before the swap starts.
		traffic.waitEach(t, 20)
		next := ingressRoute(ns, names[i], "swap", backends[i])
		if _, err := w.Create(ctx, next); err != nil {
			t.Fatalf("IngressRoute %s: %v", next.GetName(), err)
		}
		if err := operatorClient(t).Delete(ctx, old); err != nil {
			t.Fatalf("delete IngressRoute %s: %v", old.GetName(), err)
		}
		settle(t, w)
		// Until every router answers from the new backend, and some more.
		traffic.waitFrom(t, backends[i], 20)
		answers := traffic.stop()
		var failed []string
		for router, got := range answers {
			counts := map[string]int{}
			for _, a := range got {
				switch {
				case a.err != "":
					failed = append(failed, fmt.Sprintf("%s at %s: %s", router, a.at.Format(time.RFC3339Nano), a.err))
				case a.status != http.StatusOK:
					failed = append(failed, fmt.Sprintf("%s at %s: status %d from %q", router, a.at.Format(time.RFC3339Nano), a.status, a.pod))
				case a.pod != backends[i-1] && a.pod != backends[i]:
					failed = append(failed, fmt.Sprintf("%s at %s: answered by %q", router, a.at.Format(time.RFC3339Nano), a.pod))
				}
				counts[a.pod]++
			}
			t.Logf("swap %s to %s: router %s answered %d requests, by backend %v", names[i-1], names[i], router, len(got), counts)
		}
		if len(failed) > 0 {
			t.Fatalf("swap of %s to %s left a router without the host: %d failed answers, first %v", names[i-1], names[i], len(failed), failed[:min(len(failed), 10)])
		}
		old = next
	}

	// The traffic sees a gap when there is one: with the old IngressRoute deleted before the
	// new one is written, every router answers 404 until it installs the new one.
	traffic := startTraffic(t, routers, host, limit)
	traffic.waitEach(t, 20)
	if err := operatorClient(t).Delete(ctx, old); err != nil {
		t.Fatalf("delete IngressRoute %s: %v", old.GetName(), err)
	}
	traffic.waitFor(t, "a 404 on every router once the host has no IngressRoute", func(got []swapAnswer) bool {
		return len(got) > 0 && got[len(got)-1].status == http.StatusNotFound
	})
	last := ingressRoute(ns, "route-c", "swap", backends[0])
	if _, err := w.Create(ctx, last); err != nil {
		t.Fatalf("IngressRoute %s: %v", last.GetName(), err)
	}
	settle(t, w)
	traffic.waitFrom(t, backends[0], 5)
	traffic.stop()
}

// swapAnswer is one request of the traffic to one router.
type swapAnswer struct {
	at     time.Time
	status int
	pod    string
	err    string
}

// swapTraffic sends requests for a host to every router pod, each on a new connection, until
// stopped, and keeps every answer.
type swapTraffic struct {
	mu      sync.Mutex
	answers map[string][]swapAnswer
	cancel  context.CancelFunc
	done    sync.WaitGroup
}

// startTraffic opens a port forward to every router's websecure port and sends to each, at a
// quarter of the cell's rate limit for one source, so Traefik never answers 429.
func startTraffic(t *testing.T, routers []corev1.Pod, host string, limit float64) *swapTraffic {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tr := &swapTraffic{answers: map[string][]swapAnswer{}, cancel: cancel}
	t.Cleanup(cancel)
	interval := time.Duration(float64(time.Second) * 4 / limit)
	for _, pod := range routers {
		address, stop := forwardTo(t, pod, websecurePort)
		client := hostClient(address, host)
		tr.done.Add(1)
		go func(name string) {
			defer tr.done.Done()
			defer stop()
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				a := askOnce(ctx, client, host)
				if ctx.Err() != nil {
					// The request the stop cut short is no answer of the router.
					return
				}
				tr.mu.Lock()
				tr.answers[name] = append(tr.answers[name], a)
				tr.mu.Unlock()
			}
		}(pod.Name)
	}
	return tr
}

// waitEach waits until every router answered n requests.
func (tr *swapTraffic) waitEach(t *testing.T, n int) {
	t.Helper()
	tr.waitFor(t, fmt.Sprintf("%d answers from every router", n), func(got []swapAnswer) bool { return len(got) >= n })
}

// waitFrom waits until the last n answers of every router came from backend.
func (tr *swapTraffic) waitFrom(t *testing.T, backend string, n int) {
	t.Helper()
	tr.waitFor(t, fmt.Sprintf("%d answers in a row from %s on every router", n, backend), func(got []swapAnswer) bool {
		if len(got) < n {
			return false
		}
		for _, a := range got[len(got)-n:] {
			if a.err != "" || a.pod != backend {
				return false
			}
		}
		return true
	})
}

func (tr *swapTraffic) waitFor(t *testing.T, what string, done func([]swapAnswer) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		tr.mu.Lock()
		all := len(tr.answers) > 0
		for _, got := range tr.answers {
			all = all && done(got)
		}
		tr.mu.Unlock()
		if all {
			return
		}
		if time.Now().After(deadline) {
			tr.stop()
			t.Fatalf("no %s within two minutes", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop ends the traffic and returns every answer, by router.
func (tr *swapTraffic) stop() map[string][]swapAnswer {
	tr.cancel()
	tr.done.Wait()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.answers
}

// waitAnswered waits until every router answers the host from backend.
func waitAnswered(t *testing.T, routers []corev1.Pod, host, backend string, limit float64) {
	t.Helper()
	tr := startTraffic(t, routers, host, limit)
	tr.waitFrom(t, backend, 5)
	tr.stop()
}

// hostClient sends to address whatever the host resolves to, with the host as SNI, one
// connection per request: a kept connection would pin the answers to the configuration Traefik
// had when it opened it.
func hostClient(address, host string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, address)
			},
			TLSClientConfig:   &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // the router's default certificate; the answer is what the test reads
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func askOnce(ctx context.Context, client *http.Client, host string) swapAnswer {
	at := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return swapAnswer{at: at, err: err.Error()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return swapAnswer{at: at, err: err.Error()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return swapAnswer{at: at, status: resp.StatusCode, pod: resp.Header.Get("X-Pod")}
}

// forwardTo forwards a local port to port of pod through the API server, as the admin, and
// returns the local address and how to close the forward.
func forwardTo(t *testing.T, pod corev1.Pod, port string) (string, func()) {
	t.Helper()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	transport, upgrader, err := spdy.RoundTripperFor(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	url := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	stopCh, ready := make(chan struct{}), make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopCh) })
	t.Cleanup(stop)
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:" + port}, stopCh, ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 1)
	go func() { failed <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		t.Fatalf("port forward to %s/%s: %v", pod.Namespace, pod.Name, err)
	case <-time.After(time.Minute):
		t.Fatalf("port forward to %s/%s not ready within a minute", pod.Namespace, pod.Name)
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) != 1 {
		t.Fatalf("port forward to %s/%s: no local port (%v)", pod.Namespace, pod.Name, err)
	}
	return fmt.Sprintf("127.0.0.1:%d", ports[0].Local), stop
}
