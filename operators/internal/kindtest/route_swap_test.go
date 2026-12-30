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
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// A host moves from one IngressRoute to another as the cell moves it to a new routes root: the
// new IngressRoute is written, and the old one is deleted right after, with no wait for any
// router to install the new one. Every router replica answers the host without a gap: each
// request, sent on a new connection while the swap runs, is answered 200 by the old backend
// or the new one, never 404 or anything else, through every replica. That holds because Traefik builds each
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
	first := startTraffic(t, host, limit)
	first.waitFrom(t, routers, backends[0], 5)
	first.stop()

	for i := 1; i < len(backends); i++ {
		traffic := startTraffic(t, host, limit)
		// The traffic reaches every router before the swap starts.
		traffic.waitEach(t, routers, 10)
		next := ingressRoute(ns, names[i], "swap", backends[i])
		if _, err := w.Create(ctx, next); err != nil {
			t.Fatalf("IngressRoute %s: %v", next.GetName(), err)
		}
		if err := operatorClient(t).Delete(ctx, old); err != nil {
			t.Fatalf("delete IngressRoute %s: %v", old.GetName(), err)
		}
		settle(t, w)
		// Until every router answers from the new backend, and some more.
		traffic.waitFrom(t, routers, backends[i], 10)
		answers := traffic.stop()
		var failed []string
		for router, got := range byRouter(answers) {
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
	traffic := startTraffic(t, host, limit)
	traffic.waitEach(t, routers, 10)
	if err := operatorClient(t).Delete(ctx, old); err != nil {
		t.Fatalf("delete IngressRoute %s: %v", old.GetName(), err)
	}
	// Twenty 404 in a row, on new connections the replicas share: none of them has the host.
	traffic.waitLast(t, http.StatusNotFound, 20)
	last := ingressRoute(ns, "route-c", "swap", backends[0])
	if _, err := w.Create(ctx, last); err != nil {
		t.Fatalf("IngressRoute %s: %v", last.GetName(), err)
	}
	settle(t, w)
	traffic.waitFrom(t, routers, backends[0], 5)
	traffic.stop()
}

// swapAnswer is one request of the traffic.
type swapAnswer struct {
	at     time.Time
	status int
	pod    string
	router string
	err    string
}

// swapTraffic sends requests for a host through the websecure entry point of the cell, each on
// a new connection so the router replicas share them, until stopped, and keeps every answer.
type swapTraffic struct {
	mu      sync.Mutex
	answers []swapAnswer
	cancel  context.CancelFunc
	done    sync.WaitGroup
}

// startTraffic sends at half the cell's rate limit for one source, so Traefik never answers
// 429.
func startTraffic(t *testing.T, host string, limit float64) *swapTraffic {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tr := &swapTraffic{cancel: cancel}
	t.Cleanup(cancel)
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // Traefik's default certificate in kind
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
		// A new connection per request: a kept one would pin the answers to one replica and
		// to the configuration it had when the connection opened.
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	tick := time.NewTicker(time.Duration(float64(time.Second) * 2 / limit))
	tr.done.Add(1)
	go func() {
		defer tr.done.Done()
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			a := askOnce(ctx, client, host)
			if ctx.Err() != nil {
				// The request the stop cut short is no answer of the routers.
				return
			}
			tr.mu.Lock()
			tr.answers = append(tr.answers, a)
			tr.mu.Unlock()
		}
	}()
	return tr
}

// byRouter is the answers each router replica forwarded, by its name: an answer no backend
// wrote (a 404 of Traefik's own, an error) names no router.
func byRouter(answers []swapAnswer) map[string][]swapAnswer {
	by := map[string][]swapAnswer{}
	for _, a := range answers {
		by[a.router] = append(by[a.router], a)
	}
	return by
}

// waitEach waits until every router forwarded n requests.
func (tr *swapTraffic) waitEach(t *testing.T, routers []corev1.Pod, n int) {
	t.Helper()
	tr.waitFor(t, fmt.Sprintf("%d answers through every router", n), func(answers []swapAnswer) bool {
		by := byRouter(answers)
		for _, r := range routers {
			if len(by[r.Name]) < n {
				return false
			}
		}
		return true
	})
}

// waitFrom waits until the last n answers through every router came from backend.
func (tr *swapTraffic) waitFrom(t *testing.T, routers []corev1.Pod, backend string, n int) {
	t.Helper()
	tr.waitFor(t, fmt.Sprintf("%d answers in a row from %s through every router", n, backend), func(answers []swapAnswer) bool {
		by := byRouter(answers)
		for _, r := range routers {
			got := by[r.Name]
			if len(got) < n {
				return false
			}
			for _, a := range got[len(got)-n:] {
				if a.pod != backend {
					return false
				}
			}
		}
		return len(answers) >= n && answers[len(answers)-1].pod == backend
	})
}

// waitLast waits until the last n answers all have status.
func (tr *swapTraffic) waitLast(t *testing.T, status, n int) {
	t.Helper()
	tr.waitFor(t, fmt.Sprintf("%d answers in a row with status %d", n, status), func(answers []swapAnswer) bool {
		if len(answers) < n {
			return false
		}
		for _, a := range answers[len(answers)-n:] {
			if a.status != status {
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
		answers := slices.Clone(tr.answers)
		tr.mu.Unlock()
		if done(answers) {
			return
		}
		if time.Now().After(deadline) {
			tr.stop()
			last := answers[max(0, len(answers)-5):]
			t.Fatalf("no %s within two minutes: %d answers, the last %+v", what, len(answers), last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop ends the traffic and returns every answer.
func (tr *swapTraffic) stop() []swapAnswer {
	tr.cancel()
	tr.done.Wait()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.answers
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
	return swapAnswer{at: at, status: resp.StatusCode, pod: resp.Header.Get("X-Pod"), router: resp.Header.Get("X-Router")}
}
