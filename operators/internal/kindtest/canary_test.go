// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/canary"
)

// The measurement, fixed before the run. A window is a thousand answers. Traefik's weighted
// round robin is deterministic, so each router lands within a few answers of the weight; five
// points leave room for the requests in flight when the window opens. Each router replica must
// answer at least minPerRouter of a window, or the window proves nothing about it.
const (
	window         = 1000
	shareTolerance = 0.05
	minPerRouter   = 100
	// loadShareOfLimit is the share of the cell's rate limit (cellRateLimit) the whole load
	// sends. The websecure entry point puts traefik/rate-limit in front of every route, the
	// canary's too, and all the load comes from one source: above the limit the routers answer
	// 429 and no window is clean. The canary is judged on its shares, not on the limit.
	loadShareOfLimit = 0.9
)

// load sends requests to host through Traefik's websecure entry point, from four clients, and
// streams of one second each (/sse) from two more, loadShareOfLimit of the cell's rate limit in all, so that requests are in flight across every
// change; it accounts for each one: answered (status 200 with no redirect followed, the whole
// body, from one of the pods the promotion has, through a router that names itself), failed,
// or cut by the end of the load.
type load struct {
	mu sync.Mutex
	// answers counts the answers by router replica, then by pod.
	answers  map[string]map[string]int
	pods     map[string]bool
	sent     int
	answered int
	cut      int
	failures int
	// streams counts the streams answered whole. marks counts the marks set (each right after
	// a change), and crossed the streams answered whole that had their headers before a mark
	// and ended after it: requests in flight across a change.
	streams int
	marks   int
	crossed int
	first   string
	last    string
	stop    func()
}

func startLoad(t *testing.T, host string, pods ...string) *load {
	t.Helper()
	l := &load{answers: map[string]map[string]int{}, pods: map[string]bool{}}
	for _, p := range pods {
		l.pods[p] = true
	}
	transport := &http.Transport{
		TLSClientConfig: tlsTo(host),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
		// A new connection per request, so each one is balanced across the router replicas.
		DisableKeepAlives: true,
	}
	hc := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		// A redirect is an unexpected answer, not a hop to follow.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithCancel(context.Background())
	// Each tick lets one client send one request.
	pace := time.NewTicker(time.Duration(float64(time.Second) / (loadShareOfLimit * cellRateLimit(t))))
	next := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-pace.C:
			return true
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next() {
				l.mu.Lock()
				l.sent++
				l.mu.Unlock()
				l.account(ctx, hc, "/")
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next() {
				l.mu.Lock()
				l.sent++
				l.mu.Unlock()
				l.account(ctx, hc, "/sse")
			}
		}()
	}
	var once sync.Once
	l.stop = func() {
		once.Do(func() {
			cancel()
			wg.Wait()
			pace.Stop()
			transport.CloseIdleConnections()
		})
	}
	t.Cleanup(l.stop)
	return l
}

// stream is the body /sse answers.
const stream = "data: 0\n\ndata: 1\n\ndata: 2\n\ndata: 3\n\ndata: 4\n\n"

// account sends one request to path and counts how it ended. An answer received whole is
// judged on what it is, even when the load ends meanwhile; only a request the end of the load
// interrupted is cut.
func (l *load) account(ctx context.Context, hc *http.Client, path string) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostOf("web")+path, nil)
	resp, err := hc.Do(req)
	var body []byte
	mark := -1
	if err == nil {
		l.mu.Lock()
		mark = l.marks
		l.mu.Unlock()
		body, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	want := "ok\n"
	if path == "/sse" {
		want = stream
	}
	switch {
	// A status already received is judged even when the end of the load cuts its body.
	case resp != nil && resp.StatusCode != http.StatusOK:
		l.fail(fmt.Sprintf("%s: status %d, body %q", path, resp.StatusCode, body))
	case err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled):
		l.cut++
	case err != nil:
		l.fail(path + ": " + err.Error())
	case string(body) != want:
		l.fail(fmt.Sprintf("%s: status %d, body %q", path, resp.StatusCode, body))
	case !l.pods[resp.Header.Get("X-Pod")] || resp.Header.Get("X-Router") == "":
		l.fail(fmt.Sprintf("%s: an answer from pod %q through router %q", path, resp.Header.Get("X-Pod"), resp.Header.Get("X-Router")))
	case path == "/sse":
		l.streams++
		if l.marks > mark {
			l.crossed++
		}
	default:
		router := resp.Header.Get("X-Router")
		if l.answers[router] == nil {
			l.answers[router] = map[string]int{}
		}
		l.answers[router][resp.Header.Get("X-Pod")]++
		l.answered++
	}
}

// marked sets a mark right after a change and returns the streams that crossed one so far.
func (l *load) marked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.marks++
	return l.crossed
}

// crossedSince waits until a stream that had its headers before the mark crossed was set is
// answered whole after it.
func (l *load) crossedSince(t *testing.T, crossed int, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		l.mu.Lock()
		n := l.crossed
		l.mu.Unlock()
		if n > crossed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no stream open across it was answered whole", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *load) fail(why string) {
	if l.failures == 0 {
		l.first = why
	}
	l.last = why
	l.failures++
}

// failed returns the failures counted so far and the first one.
func (l *load) failed() (int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failures, l.first
}

// lastFailure returns the latest failure, which tells what fails now when the first one was
// only the routes not installed yet.
func (l *load) lastFailure() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

func (l *load) counts() (map[string]map[string]int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := map[string]map[string]int{}
	for r, pods := range l.answers {
		c[r] = map[string]int{}
		for p, n := range pods {
			c[r][p] = n
		}
	}
	return c, l.failures
}

// next measures the next n answers: by router replica, the answers and the candidate's among
// them, and the failures.
func (l *load) next(t *testing.T, candidate string, n int) (map[string][2]int, int) {
	t.Helper()
	base, failedBase := l.counts()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		now, failed := l.counts()
		by, total := map[string][2]int{}, 0
		for r, pods := range now {
			for p, k := range pods {
				d := k - base[r][p]
				v := by[r]
				v[0] += d
				if p == candidate {
					v[1] += d
				}
				by[r] = v
				total += d
			}
		}
		if total >= n {
			return by, failed - failedBase
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d answers in two minutes, want %d", total, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// routerPods are the names of the router replicas serving traffic now.
func routerPods(t *testing.T, s *served) []string {
	t.Helper()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	pods, err := kube.CoreV1().Pods(s.reader.Namespace).List(context.Background(), metav1.ListOptions{LabelSelector: s.reader.Selector})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range pods.Items {
		if p.Status.PodIP != "" && p.DeletionTimestamp == nil {
			names = append(names, p.Name)
		}
	}
	sort.Strings(names)
	return names
}

// sharesMatch tells why a window does not show weight(router) for each router replica, or
// nil: every replica answered at least minPerRouter, the candidate's share on each is within
// shareTolerance of its weight, and nothing failed.
func sharesMatch(by map[string][2]int, failed int, routers []string, weight func(router string) int64) error {
	if failed != 0 {
		return fmt.Errorf("%d requests failed in the window", failed)
	}
	for _, r := range routers {
		v := by[r]
		if v[0] < minPerRouter {
			return fmt.Errorf("router %s answered %d of the window, want at least %d (all: %v)", r, v[0], minPerRouter, by)
		}
		share := float64(v[1]) / float64(v[0])
		if math.Abs(share-float64(weight(r))/100) > shareTolerance {
			return fmt.Errorf("router %s sent %.3f of %d answers to the candidate, want %d%% (all: %v)", r, share, v[0], weight(r), by)
		}
	}
	return nil
}

// checkShares measures one window and requires weight(router) on every router replica.
func checkShares(t *testing.T, s *served, l *load, candidate string, weight func(string) int64) {
	t.Helper()
	routers := routerPods(t, s)
	by, failed := l.next(t, candidate, window)
	if err := sharesMatch(by, failed, routers, weight); err != nil {
		t.Fatal(err)
	}
	t.Logf("window of %d answers, by router (answers, candidate's): %v", window, by)
}

// waitShares measures windows until one shows weight(router) on every router replica, for
// the moment the routers take to install a change. Every window must be free of failures,
// unless tolerant: before the measured run starts, a replica may still be installing the
// routes, and the wait is for a clean window. Each replica in present must be among the
// measured ones, along with at least one other.
func waitShares(t *testing.T, s *served, l *load, candidate string, what string, tolerant bool, weight func(string) int64, present ...string) {
	t.Helper()
	routers := routerPods(t, s)
	for _, r := range present {
		if !slices.Contains(routers, r) || len(routers) < 2 {
			t.Fatalf("%s: router replica %s is not measured with another one, the replicas are %v", what, r, routers)
		}
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		by, failed := l.next(t, candidate, window)
		if failed != 0 && !tolerant {
			_, first := l.failed()
			t.Fatalf("%s: %d requests failed; the first of the run: %s", what, failed, first)
		}
		err := sharesMatch(by, failed, routers, weight)
		if err == nil {
			t.Logf("%s: window of %d answers, by router (answers, candidate's): %v", what, window, by)
			return
		}
		if time.Now().After(deadline) {
			total, first := l.failed()
			t.Fatalf("%s: no clean window within two minutes: %v; %d requests failed in all, the first: %s; the last: %s", what, err, total, first, l.lastFailure())
		}
	}
}

func every(weight int64) func(string) int64 { return func(string) int64 { return weight } }

// weightedRoute routes host to TraefikService service at priority, or straight to the Service
// stable when service is empty.
func weightedRoute(ns, name, host, service, stable string, priority int64) *unstructured.Unstructured {
	to := map[string]any{"name": stable, "port": int64(80)}
	if service != "" {
		to = map[string]any{"name": service, "kind": "TraefikService"}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"match": "Host(`" + hostOf(host) + "`)", "kind": "Rule", "priority": priority,
			"services": []any{to},
		}}},
	}}
}

// driver runs the canary's reconciles and keeps the decisions they took.
type driver struct {
	t     *testing.T
	c     *canary.Canary
	taken []canary.Decision
}

// retryable are the errors after which a reconcile is simply taken again.
func retryable(err error) bool {
	return errors.Is(err, canary.ErrNotServed) || errors.Is(err, canary.ErrStaleEvidence) ||
		errors.Is(err, canary.ErrStateMoved) || errors.Is(err, canary.ErrRaced)
}

// until reconciles until stop holds for the state, waiting a moment after a verification the
// routers do not pass yet.
func (d *driver) until(within time.Duration, stop func(canary.State) bool) {
	d.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(within)
	for {
		s, _, err := d.c.State(ctx)
		if err != nil {
			d.t.Fatal(err)
		}
		if stop(s) {
			return
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("the canary did not get there within %s: state %+v, decisions %v", within, s, d.taken)
		}
		dec, err := d.c.Reconcile(ctx)
		d.taken = append(d.taken, dec)
		switch {
		case retryable(err):
			time.Sleep(500 * time.Millisecond)
		case err != nil:
			d.t.Fatal(err)
		}
	}
}

// once reconciles once and returns the decision; a verification the routers do not pass yet
// is not an error.
func (d *driver) once() canary.Decision {
	d.t.Helper()
	dec, err := d.c.Reconcile(context.Background())
	d.taken = append(d.taken, dec)
	if err != nil && !retryable(err) {
		d.t.Fatal(err)
	}
	return dec
}

func certifiedAt(step int) func(canary.State) bool {
	return func(s canary.State) bool {
		return s.Phase == canary.PhaseProgress && s.Verified == step && s.VerifiedGeneration == s.Generation
	}
}

// heldVerification passes the routers' answer to the canary only when the test lets it: once
// armed, a check of weights the routers passed waits, so the test can deliver it late, after
// the object it was taken on is gone. Only a check of weights is held: the check of step 0
// before a publication passes through.
type heldVerification struct {
	routers canary.Routers
	mu      sync.Mutex
	armed   bool
	weights map[string]int64
	passed  chan struct{}
	release chan struct{}
}

func (h *heldVerification) ServesWeights(ctx context.Context, namespace, name, rule, entryPoint string, weights map[string]int64) error {
	if err := h.routers.ServesWeights(ctx, namespace, name, rule, entryPoint, weights); err != nil {
		return err
	}
	h.mu.Lock()
	armed := h.armed && maps.Equal(weights, h.weights)
	if armed {
		h.armed = false
	}
	h.mu.Unlock()
	if armed {
		close(h.passed)
		<-h.release
	}
	return nil
}

// The canary of a server published 50 while 20 is its certified step, and the operator stops
// before it certifies 50. The weighted TraefikService is then deleted from outside, with one
// router replica's provider lagging, and deleted again during the recovery, while a
// verification of the recovery is in flight; that verification is delivered after the second
// loss. The stable route serves throughout, with every request accounted for and none failed
// from before the first deletion to the end; the recovery certifies nothing while a router has
// not installed it, the late verification certifies nothing, and the canary comes back
// exactly to 20, certified on the recovery generation in force, before it publishes anything
// above 20. Every router replica carries traffic in every window, and each follows the
// distribution it installed.
func TestCanaryRecoversFromMissingWeightedService(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, lag := apiProxy(t)
	held := heldRouter(t, kube, endpoint)
	s := serve(t, "canary")
	confirmed := s.revision(t, 1, "a")
	candidate := s.revision(t, 2, "b")
	settle(t, s.w)

	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	p := canary.Promotion{Namespace: s.ns, Name: "web", Confirmed: confirmed, Candidate: candidate, Port: 80, EntryPoint: "websecure", Steps: []int64{0, 20, 50, 100},
		ConfirmedWorkload: canary.Workload{GVK: pod, Name: confirmed}, CandidateWorkload: canary.Workload{GVK: pod, Name: candidate},
		Rule: "Host(`" + hostOf("web") + "`)"}
	newCanary := func(r canary.Routers) *canary.Canary {
		return &canary.Canary{Writer: s.w, Reader: operatorClient(t), Routers: r, Promotion: p}
	}
	for _, route := range []*unstructured.Unstructured{
		weightedRoute(s.ns, "web-stable", "web", "", confirmed, 10),
		weightedRoute(s.ns, "web", "web", p.Name, "", 20),
	} {
		if _, err := s.w.Create(ctx, route); err != nil {
			t.Fatalf("IngressRoute %s: %v", route.GetName(), err)
		}
	}
	settle(t, s.w)
	l := startLoad(t, "web", confirmed, candidate)
	waitShares(t, s, l, candidate, "before the canary", true, every(0))
	// From here on no request may fail.
	base, _ := l.failed()

	first := &driver{t: t, c: newCanary(s.reader)}
	if err := first.c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	first.until(3*time.Minute, certifiedAt(0))
	first.until(3*time.Minute, certifiedAt(1))
	checkShares(t, s, l, candidate, every(20))
	// The 50 step goes out; the operator stops before it certifies it.
	if dec := first.once(); dec.Kind != canary.Publish || dec.Step != 2 {
		t.Fatalf("after certifying 20 the canary decided %v, want to publish 50", dec)
	}
	before, _, err := first.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitServes(t, s, p, 2, before.Generation)

	// The first loss, with the held replica's provider lagging. Until the operator recreates
	// the object, the replicas that saw the deletion serve the stable route alone, and the
	// held one still serves 50.
	lag.shut()
	deleteWeighted(t, p)
	streamed := l.marked()
	waitShares(t, s, l, candidate, "the weighted object deleted, one replica held", false, func(r string) int64 {
		if r == held.Name {
			return 50
		}
		return 0
	}, held.Name)

	l.crossedSince(t, streamed, "the first deletion")
	hv := &heldVerification{routers: s.reader}
	second := &driver{t: t, c: newCanary(hv)}
	second.until(time.Minute, func(st canary.State) bool {
		return st.WeightedUID != "" && st.Generation == before.Generation+1
	})
	// The recovery publishes the frozen 20 only once every replica serves the recreated object
	// at step 0. The held replica has not seen it: nothing is published or certified.
	for range 10 {
		second.once()
		time.Sleep(500 * time.Millisecond)
	}
	st, _, err := second.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.VerifiedGeneration == st.Generation {
		t.Fatalf("the recovery certified %d while router %s had not installed the recreated object: %+v", p.Steps[st.Verified], held.Name, st)
	}

	// The replica catches up; the next verification of 20 passes the routers and is held.
	hv.mu.Lock()
	hv.armed, hv.passed, hv.release = true, make(chan struct{}), make(chan struct{})
	hv.weights = p.Weights(1, before.Generation+1)
	hv.mu.Unlock()
	lag.reopen()
	late := make(chan error, 1)
	var lateTaken []canary.Decision
	go func() {
		for {
			dec, err := second.c.Reconcile(ctx)
			lateTaken = append(lateTaken, dec)
			if dec.Kind == canary.Verify && !errors.Is(err, canary.ErrNotServed) {
				late <- err
				return
			}
			if err != nil && !retryable(err) {
				late <- err
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
	select {
	case <-hv.passed:
	case err := <-late:
		t.Fatalf("the recovery's verification ended before it was held: %v", err)
	case <-time.After(3 * time.Minute):
		t.Fatal("no verification of the recovery passed the routers within three minutes")
	}

	// The second loss, with that verification in flight. Every replica serves the stable route
	// alone until the operator recreates the object.
	deleteWeighted(t, p)
	streamedAgain := l.marked()
	waitShares(t, s, l, candidate, "the weighted object deleted again", false, every(0))
	l.crossedSince(t, streamedAgain, "the second deletion")
	third := &driver{t: t, c: newCanary(s.reader)}
	third.until(time.Minute, func(st canary.State) bool {
		return st.WeightedUID != "" && st.Generation == before.Generation+2
	})
	if dec := third.once(); dec.Kind != canary.Publish || dec.Step != 1 {
		t.Fatalf("on the object recreated again the recovery decided %v, want to publish the frozen 20", dec)
	}
	// The late verification is delivered now: it certifies nothing.
	mid, _, err := third.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	close(hv.release)
	if err := <-late; !errors.Is(err, canary.ErrStateMoved) && !errors.Is(err, canary.ErrStaleEvidence) {
		t.Fatalf("the verification delivered after the second loss returned %v, want it refused", err)
	}
	if after, _, err := third.c.State(ctx); err != nil || after != mid {
		t.Fatalf("the verification delivered after the second loss changed the state: %+v, was %+v (%v)", after, mid, err)
	}

	third.until(5*time.Minute, func(st canary.State) bool { return st.Phase == canary.PhaseProgress })
	st, _, err = third.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Verified != 1 || st.Generation != before.Generation+2 || st.VerifiedGeneration != st.Generation {
		t.Fatalf("the canary resumed from %+v, want 20 certified on generation %d", st, before.Generation+2)
	}
	recovery := append(append(append([]canary.Decision{}, second.taken...), lateTaken...), third.taken...)
	for _, dec := range recovery {
		if (dec.Kind == canary.Publish || dec.Kind == canary.Verify) && dec.Step != 1 {
			t.Fatalf("the recovery published or verified step %d before it resumed: %v", p.Steps[dec.Step], recovery)
		}
	}
	checkShares(t, s, l, candidate, every(20))

	third.until(3*time.Minute, certifiedAt(2))
	checkShares(t, s, l, candidate, every(50))

	l.stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures != base {
		t.Fatalf("%d requests failed from the first deletion to the end; first: %s", l.failures-base, l.first)
	}
	if l.sent != l.answered+l.streams+l.failures+l.cut || l.cut > 6 {
		t.Fatalf("requests unaccounted for: %d sent, %d answered, %d streams, %d failed, %d cut by the end", l.sent, l.answered, l.streams, l.failures, l.cut)
	}
	t.Logf("%d requests sent, %d answered, %d streams answered whole, %d failed, %d cut by the end", l.sent, l.answered, l.streams, l.failures, l.cut)
}

// waitServes waits until every router serves step of the promotion in generation.
func waitServes(t *testing.T, s *served, p canary.Promotion, step int, generation int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := s.reader.ServesWeights(context.Background(), p.Namespace, p.Name, p.Rule, p.EntryPoint, p.Weights(step, generation))
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the routers do not serve step %d within two minutes: %v", p.Steps[step], err)
		}
		time.Sleep(time.Second)
	}
}

// deleteWeighted deletes the weighted object as someone outside the operator would, and waits
// until it is gone.
func deleteWeighted(t *testing.T, p canary.Promotion) {
	t.Helper()
	ctx := context.Background()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(canary.TraefikService)
	obj.SetNamespace(p.Namespace)
	obj.SetName(p.Name)
	if err := admin.Delete(ctx, obj); err != nil {
		t.Fatalf("delete TraefikService %s/%s: %v", p.Namespace, p.Name, err)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		err := admin.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("TraefikService %s/%s still there a minute after its deletion", p.Namespace, p.Name)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
