// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type staticEdgeRoutes []placement.EdgeRoute

func (s staticEdgeRoutes) ListEdgeRoutes(context.Context) ([]placement.EdgeRoute, error) {
	return s, nil
}

type staticTenantCells map[string]string

func (s staticTenantCells) GetCell(_ context.Context, tenant string) (string, error) {
	if c, ok := s[tenant]; ok {
		return c, nil
	}
	return "", errors.New("unplaced")
}

// No token, no route: the lookup is never served unauthenticated.
func TestEdgeRouteIsNotWiredWithoutAToken(t *testing.T) {
	h, r := edgeRouteHandler(config.Config{BaseDomain: "loop-runtime.local"}, staticEdgeRoutes{}, staticTenantCells{}, nil, quietLogger())
	if h != nil || r != nil {
		t.Errorf("wired without a token: handler=%v router=%v", h, r)
	}
}

// The wired route resolves a public host under the configured public domain to the
// cell of the tenant that published it — the whole chain the edge depends on.
func TestEdgeRouteResolvesUnderTheConfiguredPublicDomain(t *testing.T) {
	cfg := config.Config{
		BaseDomain:          "loop-runtime.local",
		PublicDomain:        "prod-dev.getloopscale.app",
		PreviewPublicDomain: "preview-dev.getloopscale.app",
		EdgeRouteToken:      "tok",
	}
	h, r := edgeRouteHandler(cfg,
		staticEdgeRoutes{{Hostname: "tn-a-p-web-production.loop-runtime.local", TenantID: "tn-a"}},
		staticTenantCells{"tn-a": "cell-1"}, nil, quietLogger())
	if h == nil || r == nil {
		t.Fatal("not wired with a token")
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/internal/edge/route", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Forwarded-Host", "tn-a-p-web-production.prod-dev.getloopscale.app")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Loop-Runtime-Cell") != "cell-1" {
		t.Errorf("status=%d cell=%q", rec.Code, rec.Header().Get("X-Loop-Runtime-Cell"))
	}
}

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, map[string]string, bool) error { return nil }

// Production has no edge token — its edge is the Cloudflare Worker — but it needs the
// router to publish host → cell into the Worker's store (#448). The router runs for the
// publisher alone, and the lookup route stays unregistered without a token.
func TestEdgeRouterRunsForThePublisherWithoutServingTheRoute(t *testing.T) {
	h, r := edgeRouteHandler(config.Config{BaseDomain: "loop-runtime.local"}, staticEdgeRoutes{}, staticTenantCells{},
		nopPublisher{}, quietLogger())
	if r == nil {
		t.Fatal("no router with a publisher configured")
	}
	if h != nil {
		t.Error("the lookup route was served without a token")
	}
}

// On AWS the edge reads the routes from a CloudFront KeyValueStore: with its ARN set, the
// router gets a publisher even without the Cloudflare credentials.
func TestTheEdgeKeyValueStoreGetsAPublisher(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	cfg := config.Config{EdgeKVSARN: "arn:aws:cloudfront::000000000000:key-value-store/2b5a3c1e-0000-4000-8000-000000000001"}
	if edgeRoutePublisher(context.Background(), cfg, quietLogger()) == nil {
		t.Fatal("no publisher for a configured key value store")
	}
}

func TestNoEdgeStoreMeansNoPublisher(t *testing.T) {
	if p := edgeRoutePublisher(context.Background(), config.Config{}, quietLogger()); p != nil {
		t.Fatalf("publisher %v with no edge store configured", p)
	}
}

type staticDomainHosts []ports.DomainHost

func (s staticDomainHosts) ListActiveHosts(context.Context) ([]ports.DomainHost, error) {
	return s, nil
}

// An active custom domain is a route of its tenant: the edge resolves the host to
// the tenant's cell, and an edge that issues certificates on demand may ask for it.
func TestEdgeRouteResolvesAnActiveCustomDomain(t *testing.T) {
	cfg := config.Config{BaseDomain: "loop-runtime.local", PublicDomain: "prod-dev.getloopscale.app", EdgeRouteToken: "tok"}
	source := placement.EdgeRouteSources{
		staticEdgeRoutes{{Hostname: "tn-a-p-web-production.loop-runtime.local", TenantID: "tn-a"}},
		customDomainRoutes{hosts: staticDomainHosts{{Domain: "shop.customer.com", TenantID: "tn-a"}}},
	}
	h, r := edgeRouteHandler(cfg, source, staticTenantCells{"tn-a": "cell-1"}, nil, quietLogger())
	if h == nil || r == nil {
		t.Fatal("not wired with a token")
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/internal/edge/route?domain=shop.customer.com", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Loop-Runtime-Cell") != "cell-1" {
		t.Errorf("status=%d cell=%q; want 200 and cell-1", rec.Code, rec.Header().Get("X-Loop-Runtime-Cell"))
	}
}

type staticRouteSnapshots []ports.DeliveryRouteSnapshot

func (s staticRouteSnapshots) RouteSnapshots(context.Context) ([]ports.DeliveryRouteSnapshot, error) {
	return s, nil
}

// An environment the cell operator delivers has no ExposedRoute: the app operator writes
// those, and it does not run for it. Its hosts come from the snapshot of its latest
// revision, so the edge sends them to the tenant's cell.
func TestEdgeRouteResolvesAnEnvironmentTheOperatorDelivers(t *testing.T) {
	snapshot, err := os.ReadFile("../internal/manifests/testdata/cell-snapshot/direct-manual.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{BaseDomain: "apps.example.com", PublicDomain: "apps.example.com", EdgeRouteToken: "tok"}
	source := placement.EdgeRouteSources{newDeliveryRoutes(staticRouteSnapshots{{TenantID: "tenant-a", Snapshot: snapshot}}, prometheus.NewCounter(prometheus.CounterOpts{Name: "test_operator_delivers_total"}), quietLogger())}
	h, r := edgeRouteHandler(cfg, source, staticTenantCells{"tenant-a": "cell-1"}, nil, quietLogger())
	if h == nil || r == nil {
		t.Fatal("not wired with a token")
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/internal/edge/route?domain=tenant-a-shop-api-direct-manual.apps.example.com", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Loop-Runtime-Cell") != "cell-1" {
		t.Errorf("status=%d cell=%q; want 200 and cell-1", rec.Code, rec.Header().Get("X-Loop-Runtime-Cell"))
	}
}

// switchingRouteSnapshots answers each listing with the next of its rounds, then the last.
type switchingRouteSnapshots struct {
	rounds [][]ports.DeliveryRouteSnapshot
	next   int
}

func (s *switchingRouteSnapshots) RouteSnapshots(context.Context) ([]ports.DeliveryRouteSnapshot, error) {
	round := s.rounds[min(s.next, len(s.rounds)-1)]
	s.next++
	return round, nil
}

func directManualSnapshot(t *testing.T) []byte {
	t.Helper()
	snapshot, err := os.ReadFile("../internal/manifests/testdata/cell-snapshot/direct-manual.json")
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func hostsOf(routes []placement.EdgeRoute, tenant string) []string {
	var hosts []string
	for _, r := range routes {
		if r.TenantID == tenant {
			hosts = append(hosts, r.Hostname)
		}
	}
	return hosts
}

// A snapshot the edge cannot read is the problem of its tenant alone: the other tenants
// keep being routed, and the refusal is counted and logged with the tenant and the reason
// (#2025). Before, one such snapshot failed the whole listing, and no app of any tenant got
// a route.
func TestEdgeRouteKeepsRoutingTheOtherTenantsPastASnapshotItCannotRead(t *testing.T) {
	invalid := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_edge_route_snapshots_invalid_total"})
	var logs bytes.Buffer
	routes := newDeliveryRoutes(staticRouteSnapshots{
		{TenantID: "tenant-bad", Snapshot: []byte("{}")},
		{TenantID: "tenant-a", Snapshot: directManualSnapshot(t)},
	}, invalid, slog.New(slog.NewTextHandler(&logs, nil)))

	got, err := routes.ListEdgeRoutes(context.Background())
	if err != nil {
		t.Fatalf("one tenant's snapshot failed the listing of every tenant: %v", err)
	}
	if hosts := hostsOf(got, "tenant-a"); !slices.Equal(hosts, []string{"tenant-a-shop-api-direct-manual.apps.example.com"}) {
		t.Errorf("hosts of tenant-a = %v, want its snapshot's", hosts)
	}
	if hosts := hostsOf(got, "tenant-bad"); len(hosts) != 0 {
		t.Errorf("hosts of tenant-bad = %v, want none: it never had a snapshot the edge could read", hosts)
	}
	if n := testutil.ToFloat64(invalid); n != 1 {
		t.Errorf("invalid snapshots counted = %v, want 1", n)
	}
	if line := logs.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "tenant-bad") ||
		!strings.Contains(line, "schema version 0") {
		t.Errorf("log = %q, want an error naming tenant-bad and the reason", line)
	}
}

// A tenant whose snapshot turns unreadable keeps the routes of its last snapshot the edge
// could read, so its apps stay served; once it leaves the listing its routes go.
func TestEdgeRouteKeepsATenantsLastKnownRoutesWhileItsSnapshotIsUnreadable(t *testing.T) {
	good := directManualSnapshot(t)
	source := &switchingRouteSnapshots{rounds: [][]ports.DeliveryRouteSnapshot{
		{{TenantID: "tenant-a", Snapshot: good}},
		{{TenantID: "tenant-a", Snapshot: []byte("{")}},
		{},
	}}
	routes := newDeliveryRoutes(source, prometheus.NewCounter(prometheus.CounterOpts{Name: "test_last_known_total"}), quietLogger())
	want := []string{"tenant-a-shop-api-direct-manual.apps.example.com"}
	for round, wantHosts := range [][]string{want, want, nil} {
		got, err := routes.ListEdgeRoutes(context.Background())
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if hosts := hostsOf(got, "tenant-a"); !slices.Equal(hosts, wantHosts) {
			t.Errorf("round %d: hosts of tenant-a = %v, want %v", round, hosts, wantHosts)
		}
	}
}
