// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// legacyRateLimit is what a route rendered before #1324 names to be rate limited. The cells'
// websecure entry point now puts traefik/rate-limit in front of every route
// (infra/helm/traefik/values-cell.yaml), so such a route runs two limiters of the same rate in
// a row until it is rendered again without the reference.
func legacyRateLimit() []any {
	return []any{map[string]any{"name": "rate-limit", "namespace": "traefik"}}
}

// cellRateLimit returns the requests a second that traefik/rate-limit, as installed in the
// cell, lets one source send to one route through one router replica: its average over its
// period. A test whose load comes from one source stays below it, or Traefik answers 429.
func cellRateLimit(t *testing.T) float64 {
	t.Helper()
	mw := &unstructured.Unstructured{}
	mw.SetAPIVersion("traefik.io/v1alpha1")
	mw.SetKind("Middleware")
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: "traefik", Name: "rate-limit"}, mw); err != nil {
		t.Fatalf("read the cell's rate limit traefik/rate-limit: %v", err)
	}
	average, ok, err := unstructured.NestedInt64(mw.Object, "spec", "rateLimit", "average")
	if err != nil || !ok || average <= 0 {
		t.Fatalf("traefik/rate-limit has no positive spec.rateLimit.average (%v): %v", err, mw.Object["spec"])
	}
	period := time.Second
	if text, ok, _ := unstructured.NestedString(mw.Object, "spec", "rateLimit", "period"); ok {
		if period, err = time.ParseDuration(text); err != nil || period <= 0 {
			t.Fatalf("traefik/rate-limit has the period %q: %v", text, err)
		}
	}
	return float64(average) / period.Seconds()
}

// The cells' rate limit (infra/helm/traefik/middlewares.yaml: 100 requests a second, a burst of
// 200, per client) sits on the websecure entry point and counts each route alone: Traefik
// builds the entry point's Middlewares into each route's own chain, one limiter per route
// (#1324). limited-a/one is a route rendered before that change, which also names the limit,
// so it runs two limiters in a row; limited-a/two and limited-b/one name nothing.
//
// Every request goes over one HTTP/2 connection, so to one Traefik pod, whose counters are its
// own; httptrace proves no second connection was opened. First each limited route takes
// cellRateLimit's rate, less a tenth, for three seconds, past the burst: all answer 200, so the
// second limiter of the old route takes nothing from a client under the limit. Then
// limited-a/one is flooded and keeps being flooded while 50 requests go to each other route:
// those all answer 200, and limited-a/one still answers 429 after them, so its bucket was
// empty the whole time. Were the limit shared, the other routes would have found it empty too.
func TestRateLimitCountsEachRouteAlone(t *testing.T) {
	ctx := context.Background()
	a, b := serve(t, "rla"), serve(t, "rlb")
	ra, rb := a.revision(t, 1, "a"), b.revision(t, 1, "b")

	// limitedRoute routes host to backend on /ready, /one and /two, three routes of one
	// IngressRoute, which Traefik loads together. legacyOne makes /one name the limit itself.
	limitedRoute := func(ns, host, backend string, legacyOne bool) *unstructured.Unstructured {
		var routes []any
		for _, path := range []string{"/ready", "/one", "/two"} {
			r := map[string]any{
				"match": "Host(`" + hostOf(host) + "`) && Path(`" + path + "`)", "kind": "Rule",
				"services": []any{map[string]any{"name": backend, "port": int64(80)}},
			}
			if legacyOne && path == "/one" {
				r["middlewares"] = legacyRateLimit()
			}
			routes = append(routes, r)
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
			"metadata": map[string]any{"namespace": ns, "name": "limited"},
			"spec":     map[string]any{"entryPoints": []any{"websecure"}, "routes": routes},
		}}
	}
	a.route(t, limitedRoute(a.ns, "limited-a", ra, true), ra)
	b.route(t, limitedRoute(b.ns, "limited-b", rb, false), rb)
	settle(t, a.w)
	settle(t, b.w)
	waitInstalls(t, a.reader, a.ns, ra, true, a.routers...)
	waitInstalls(t, b.reader, b.ns, rb, true, b.routers...)

	// One HTTP/2 connection carries every request: TLS names host A, and the Host header (the
	// :authority) picks the route. dials counts the connections opened.
	var dials atomic.Int32
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{ServerName: hostOf("limited-a"), InsecureSkipVerify: true, NextProtos: []string{"h2"}}, //nolint:gosec // Traefik's self-signed default certificate in kind
		ForceAttemptHTTP2: true,
		MaxConnsPerHost:   1,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
	}}
	get := func(ctx context.Context, host, path string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostOf("limited-a")+path, nil)
		if err != nil {
			return 0, "", err
		}
		req.Host = hostOf(host)
		resp, err := c.Do(req)
		if err != nil {
			return 0, "", err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Proto, nil
	}
	// The pod behind the connection serves both IngressRoutes once /ready answers 200 on each
	// host. A route that answers 404 is not loaded yet, and one that answers 503 has no ready
	// backend yet; neither spends the limit of /one and /two, which are not asked until then.
	for _, host := range []string{"limited-a", "limited-b"} {
		deadline := time.Now().Add(2 * time.Minute)
		for {
			code, proto, err := get(ctx, host, "/ready")
			if err == nil && code == http.StatusOK {
				if proto != "HTTP/2.0" {
					t.Fatalf("%s/ready answered over %s; the test needs one HTTP/2 connection, so one Traefik pod", host, proto)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s/ready did not answer 200 within two minutes: %d, %v", host, code, err)
			}
			time.Sleep(time.Second)
		}
	}
	oneConnection := func(when string) {
		t.Helper()
		if n := dials.Load(); n != 1 {
			t.Fatalf("%s: the client opened %d connections, so the requests may have reached more than one Traefik pod", when, n)
		}
	}
	oneConnection("before the measurement")

	// steady sends to host/path at rate a second for d, one request per tick, and counts the
	// answers by status.
	steady := func(host, path string, rate float64, d time.Duration) map[int]int {
		counts := map[int]int{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		tick := time.NewTicker(time.Duration(float64(time.Second) / rate))
		defer tick.Stop()
		for end := time.Now().Add(d); time.Now().Before(end); {
			<-tick.C
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, _, err := get(ctx, host, path)
				if err != nil {
					code = -1
				}
				mu.Lock()
				counts[code]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		return counts
	}
	underLimit := 0.9 * cellRateLimit(t)
	for _, route := range []struct{ host, path string }{{"limited-a", "/one"}, {"limited-a", "/two"}, {"limited-b", "/one"}} {
		got := steady(route.host, route.path, underLimit, 3*time.Second)
		total := 0
		for _, n := range got {
			total += n
		}
		if got[http.StatusOK] != total || total < int(2*underLimit) {
			t.Fatalf("%s%s answered %v to %.0f requests a second for three seconds, want only 200: a client under the limit was refused", route.host, route.path, got, underLimit)
		}
		// The bucket refills before the next route is measured.
		time.Sleep(3 * time.Second)
	}

	// flood keeps 100 requests in flight to limited-a/one until stop, and counts its answers by
	// status, before and after the mark. 100 streams stay under Traefik's 250 per HTTP/2
	// connection, past which the client would open a second connection.
	floodCtx, stop := context.WithCancel(ctx)
	var mu sync.Mutex
	before, after := map[int]int{}, map[int]int{}
	marked := false
	var flood sync.WaitGroup
	for range 100 {
		flood.Add(1)
		go func() {
			defer flood.Done()
			for floodCtx.Err() == nil {
				code, _, err := get(floodCtx, "limited-a", "/one")
				if err != nil {
					if floodCtx.Err() != nil {
						return
					}
					code = -1
				}
				mu.Lock()
				if marked {
					after[code]++
				} else {
					before[code]++
				}
				mu.Unlock()
			}
		}()
	}
	limited := func() int {
		mu.Lock()
		defer mu.Unlock()
		return before[http.StatusTooManyRequests]
	}
	for deadline := time.Now().Add(30 * time.Second); limited() == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			stop()
			flood.Wait()
			t.Fatalf("a flood of limited-a/one got no 429 in 30 seconds (%v): the rate limit is not in front of the route", before)
		}
	}
	burst := func(host, path string, n int) map[int]int {
		counts := map[int]int{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, _, err := get(ctx, host, path)
				if err != nil {
					code = -1
				}
				mu.Lock()
				counts[code]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		return counts
	}
	side := map[string]map[int]int{}
	for _, route := range []struct{ host, path string }{{"limited-a", "/two"}, {"limited-b", "/one"}} {
		side[route.host+route.path] = burst(route.host, route.path, 50)
	}
	mu.Lock()
	marked = true
	mu.Unlock()
	// The flood goes on for a moment after the other routes were measured, to show its bucket
	// was still empty.
	time.Sleep(time.Second)
	stop()
	flood.Wait()
	oneConnection("after the measurement")
	for route, got := range side {
		if got[http.StatusOK] != 50 {
			t.Fatalf("%s answered %v to 50 requests while limited-a/one was refused (%v), want 50 times 200: the limit of one route is not that route's alone", route, got, before)
		}
	}
	if after[http.StatusTooManyRequests] == 0 {
		t.Fatalf("limited-a/one answered %v after the other routes were measured, with no 429: its bucket had refilled, so they did not prove the limits apart", after)
	}
	t.Logf("under the limit every route answered 200; flooded, limited-a/one answered %v then %v, while limited-a/two and limited-b/one answered %v", before, after, side)
}
