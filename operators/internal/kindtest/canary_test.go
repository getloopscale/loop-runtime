// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/canary"
)

// shareTolerance: Traefik's weighted round robin is deterministic, so a window of a thousand
// answers lands within a few answers of the weight; five points leave room for the requests in
// flight when the window opens.
const shareTolerance = 0.05

// load sends requests to host through Traefik's websecure entry point, from four clients, until
// the test ends, and counts who answered and what failed.
type load struct {
	mu       sync.Mutex
	answers  map[string]int
	failures int
	first    string
}

func startLoad(t *testing.T, host string) *load {
	t.Helper()
	l := &load{answers: map[string]int{}}
	transport := &http.Transport{
		TLSClientConfig: tlsTo(host),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
		// A new connection per request, so each one is balanced across the router replicas.
		DisableKeepAlives: true,
	}
	hc := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostOf(host)+"/", nil)
				resp, err := hc.Do(req)
				if ctx.Err() != nil {
					return
				}
				l.mu.Lock()
				switch {
				case err != nil:
					l.fail(err.Error())
				case resp.StatusCode != http.StatusOK || resp.Header.Get("X-Pod") == "":
					l.fail(fmt.Sprintf("status %d from pod %q", resp.StatusCode, resp.Header.Get("X-Pod")))
				default:
					l.answers[resp.Header.Get("X-Pod")]++
				}
				l.mu.Unlock()
				if resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		transport.CloseIdleConnections()
	})
	return l
}

func (l *load) fail(why string) {
	if l.failures == 0 {
		l.first = why
	}
	l.failures++
}

// failuresSince returns the failures counted so far and the first one.
func (l *load) failuresSince() (int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failures, l.first
}

// share measures, over the next n answers, the share of pod among them, and the failures.
func (l *load) share(t *testing.T, pod string, n int) (float64, int) {
	t.Helper()
	l.mu.Lock()
	base, failed := total(l.answers), l.failures
	start := l.answers[pod]
	l.mu.Unlock()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		l.mu.Lock()
		got, of, f := l.answers[pod]-start, total(l.answers)-base, l.failures-failed
		l.mu.Unlock()
		if of >= n {
			return float64(got) / float64(of), f
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d answers in two minutes, want %d", of, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func total(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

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
		case errors.Is(err, canary.ErrNotServed), errors.Is(err, canary.ErrStaleEvidence):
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
	if err != nil && !errors.Is(err, canary.ErrNotServed) {
		d.t.Fatal(err)
	}
	return dec
}

func certifiedAt(step int) func(canary.State) bool {
	return func(s canary.State) bool {
		return s.Phase == canary.PhaseProgress && s.Verified == step && s.VerifiedGeneration == s.Generation
	}
}

// The canary of a server published 50 while 20 is its certified step, and the operator stops
// before it certifies 50. The weighted TraefikService is then deleted from outside, with one
// router replica's provider lagging, and deleted again during the recovery. The stable route
// serves throughout, with no request failed from before the first deletion to after the
// recovery; the recovery certifies nothing while a router has not installed it, and the canary
// comes back exactly to 20, certified on the recovery generation in force, before it publishes
// anything above 20. The traffic follows each certified step.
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

	p := canary.Promotion{Namespace: s.ns, Name: "web", Confirmed: confirmed, Candidate: candidate, Port: 80}
	newCanary := func() *canary.Canary {
		return &canary.Canary{Writer: s.w, Reader: operatorClient(t), Routers: s.reader, Promotion: p}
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
	l := startLoad(t, "web")
	if share, _ := l.share(t, confirmed, 200); share != 1 {
		t.Fatalf("before the canary %.3f of the answers came from %s, want all", share, confirmed)
	}

	first := &driver{t: t, c: newCanary()}
	if err := first.c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	first.until(3*time.Minute, certifiedAt(0))
	first.until(3*time.Minute, certifiedAt(1))
	checkShare(t, l, candidate, 20)
	// The 50 step goes out; the operator stops before it certifies it.
	if dec := first.once(); dec.Kind != canary.Publish || dec.Step != 2 {
		t.Fatalf("after certifying 20 the canary decided %v, want to publish 50", dec)
	}
	waitServes(t, s, p, 2)
	before, _, err := first.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// From here on no request may fail.
	base, _ := l.failuresSince()
	lag.shut()
	deleteWeighted(t, p)
	second := &driver{t: t, c: newCanary()}
	second.until(time.Minute, func(st canary.State) bool { return st.WeightedUID != "" && st.Generation == before.Generation+1 })
	// The held replica has not seen the recreated object: nothing is certified.
	for range 10 {
		second.once()
		time.Sleep(500 * time.Millisecond)
	}
	st, _, err := second.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.VerifiedGeneration == st.Generation {
		t.Fatalf("the recovery certified %d while router %s had not installed the recreated object: %+v", canary.Steps[st.Verified], held.Name, st)
	}
	lag.reopen()
	second.until(3*time.Minute, func(st canary.State) bool { return st.Verified == 0 && st.VerifiedGeneration == st.Generation })

	// A second loss, in the middle of the recovery.
	deleteWeighted(t, p)
	second.until(5*time.Minute, func(st canary.State) bool { return st.Phase == canary.PhaseProgress })
	st, _, err = second.c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Verified != 1 || st.Generation != before.Generation+2 || st.VerifiedGeneration != st.Generation {
		t.Fatalf("the canary resumed from %+v, want 20 certified on generation %d", st, before.Generation+2)
	}
	for _, dec := range second.taken {
		if dec.Kind == canary.Publish && dec.Step > 1 {
			t.Fatalf("the recovery published step %d before it resumed: %v", canary.Steps[dec.Step], second.taken)
		}
	}
	checkShare(t, l, candidate, 20)
	if failed, why := l.failuresSince(); failed != base {
		t.Fatalf("%d requests failed from the first deletion to the resume; first: %s", failed-base, why)
	}

	second.until(3*time.Minute, certifiedAt(2))
	checkShare(t, l, candidate, 50)
	if failed, why := l.failuresSince(); failed != base {
		t.Fatalf("%d requests failed from the first deletion to 50; first: %s", failed-base, why)
	}
}

// checkShare measures a thousand answers and checks that candidate's share is its weight.
func checkShare(t *testing.T, l *load, candidate string, weight int64) {
	t.Helper()
	share, failed := l.share(t, candidate, 1000)
	if failed != 0 || math.Abs(share-float64(weight)/100) > shareTolerance {
		t.Fatalf("at weight %d the candidate answered %.3f of a thousand requests, with %d failures", weight, share, failed)
	}
	t.Logf("weight %d: candidate share %.3f over a thousand answers", weight, share)
}

// waitServes waits until every router serves step of the promotion.
func waitServes(t *testing.T, s *served, p canary.Promotion, step int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := s.reader.ServesWeights(context.Background(), p.Namespace, p.Name, p.Weights(step))
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the routers do not serve step %d within two minutes: %v", canary.Steps[step], err)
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
