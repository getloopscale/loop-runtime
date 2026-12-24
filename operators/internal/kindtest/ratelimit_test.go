// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// rateLimitPlacement is where an app route finds its rate limit Middleware, as the renderer
// places it (AppRateLimitMiddleware and AppMiddlewareNamespace in
// api/internal/manifests/renderer_ingress.go): the shared one in traefik.
func rateLimitPlacement(_ string) string { return "traefik" }

// The rate limit of an app route counts that route alone: Traefik builds one limiter per
// router that references the Middleware, so routes sharing one Middleware, in one environment
// or in two, never spend each other's requests. A limit of one request an hour shows it: each
// route answers its first request and refuses its second with 429, whatever the others did.
// Every request goes over one kept-alive connection, so one Traefik pod, whose counters are
// its own, answers them all. The Middleware is written as the cluster admin, because the
// property is Traefik's own (#1324).
func TestRateLimitCountsEachRouteAlone(t *testing.T) {
	ctx := context.Background()
	a, b := serve(t, "rla"), serve(t, "rlb")
	ra, rb := a.revision(t, 1, "a"), b.revision(t, 1, "b")

	limitName := "kind-rate-limit-" + runID
	written := map[string]bool{}
	for _, ns := range []string{rateLimitPlacement(a.ns), rateLimitPlacement(b.ns)} {
		if written[ns] {
			continue
		}
		written[ns] = true
		mw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": ns, "name": limitName},
			"spec":     map[string]any{"rateLimit": map[string]any{"average": int64(1), "period": "1h", "burst": int64(1)}},
		}}
		if err := admin.Create(ctx, mw); err != nil {
			t.Fatalf("the rate limit Middleware in %s: %v", ns, err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), mw) })
	}

	// limitedRoute routes host to backend: /ready without a limit, and /one and /two each
	// through the rate limit.
	limitedRoute := func(ns, host, backend string) *unstructured.Unstructured {
		svc := []any{map[string]any{"name": backend, "port": int64(80)}}
		limit := []any{map[string]any{"name": limitName, "namespace": rateLimitPlacement(ns)}}
		match := func(path string) string {
			return "Host(`" + hostOf(host) + "`) && Path(`" + path + "`)"
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
			"metadata": map[string]any{"namespace": ns, "name": "limited"},
			"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{
				map[string]any{"match": match("/ready"), "kind": "Rule", "services": svc},
				map[string]any{"match": match("/one"), "kind": "Rule", "services": svc, "middlewares": limit},
				map[string]any{"match": match("/two"), "kind": "Rule", "services": svc, "middlewares": limit},
			}},
		}}
	}
	a.route(t, limitedRoute(a.ns, "limited-a", ra), ra)
	b.route(t, limitedRoute(b.ns, "limited-b", rb), rb)
	settle(t, a.w)
	settle(t, b.w)
	waitInstalls(t, a.reader, a.ns, ra, true, a.routers...)
	waitInstalls(t, b.reader, b.ns, rb, true, b.routers...)

	// One connection, kept alive, for every request: TLS names host A, and the Host header
	// picks the route, which Traefik matches by the header.
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{ServerName: hostOf("limited-a"), InsecureSkipVerify: true}, //nolint:gosec // Traefik's self-signed default certificate in kind
		MaxConnsPerHost: 1,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
	}}
	status := func(host, path string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostOf("limited-a")+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = hostOf(host)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s%s: %v", host, path, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	// The pod behind this connection loaded both routes once /ready answers on each host. A
	// limited route that answers 404 is still waiting for its Middleware: Traefik disables a
	// route whose Middleware it has not loaded, and a route it disabled spends nothing.
	first := func(host, path string) {
		deadline := time.Now().Add(2 * time.Minute)
		for {
			got := status(host, path)
			if got == http.StatusOK {
				return
			}
			if got != http.StatusNotFound || time.Now().After(deadline) {
				t.Fatalf("the first request to %s%s answered %d, want 200", host, path, got)
			}
			time.Sleep(time.Second)
		}
	}
	first("limited-a", "/ready")
	first("limited-b", "/ready")

	first("limited-a", "/one")
	want := func(host, path string, code int) {
		if got := status(host, path); got != code {
			t.Fatalf("%s%s answered %d, want %d: the limit of one route is not that route's alone", host, path, got, code)
		}
	}
	want("limited-a", "/one", http.StatusTooManyRequests)
	first("limited-a", "/two")
	want("limited-a", "/one", http.StatusTooManyRequests)
	want("limited-a", "/two", http.StatusTooManyRequests)
	first("limited-b", "/one")
	want("limited-b", "/one", http.StatusTooManyRequests)
	want("limited-a", "/one", http.StatusTooManyRequests)
	t.Logf("each of the routes %s/one, %s/two and %s/one answered once and then 429, past the others' spent limit", a.ns, a.ns, b.ns)
}
