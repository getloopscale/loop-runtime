// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// servedFixture is a server's objects as Rewrite leaves them: its instance web-r2 under
// workload root web-workload, a stable route and a domain route to it that end with its
// revision Middleware, and a canary's weighted route that the probe leaves to the promotion.
func servedFixture() (celldelivery.Snapshot, []celldelivery.SnapshotObject, celldelivery.Placement, roots.Record) {
	snap := celldelivery.Snapshot{Roots: []celldelivery.SnapshotRoot{
		{Name: "web-workload", Unit: loopruntimev1.OwnershipUnitWorkload},
		{Name: "web-routes", Unit: loopruntimev1.OwnershipUnitRoutes},
		{Name: "web-domain", Unit: loopruntimev1.OwnershipUnitDomain},
		{Name: "web-canary", Unit: loopruntimev1.OwnershipUnitCanary},
	}}
	route := func(match string) map[string]any {
		return map[string]any{"match": match, "services": []any{map[string]any{"name": "web-r2", "port": int64(8080)}},
			"middlewares": []any{map[string]any{"name": "web-strip"}, map[string]any{"name": "web-revision-r2"}}}
	}
	ingress := func(name string, routes ...map[string]any) map[string]any {
		list := make([]any, 0, len(routes))
		for _, r := range routes {
			list = append(list, r)
		}
		return map[string]any{"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
			"metadata": map[string]any{"name": name}, "spec": map[string]any{"routes": list}}
	}
	objects := []celldelivery.SnapshotObject{
		{Root: "web-workload", Manifest: map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "web-r2"}}},
		{Root: "web-workload", Manifest: map[string]any{"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware", "metadata": map[string]any{"name": "web-revision-r2"}}},
		{Root: "web-routes", Manifest: ingress("web", route("Host(`web.apps.example.com`) || Host(`b.apps.example.com`)"))},
		{Root: "web-domain", Manifest: ingress("web-domain", route("Host(`www.example.com`)"), route("Host(`b.apps.example.com`)"))},
		{Root: "web-canary", Manifest: ingress("web-canary", map[string]any{"match": "Host(`web.apps.example.com`) && Header(`x`, `y`)",
			"services": []any{map[string]any{"name": "web-canary", "kind": "TraefikService"}}})},
	}
	p := celldelivery.Placement{Serving: map[string]string{"web-workload": "web-r2"}}
	rec := roots.Record{Roots: map[string]roots.Root{"web-r2": {Name: "web-r2", Revision: 2}}}
	return snap, objects, p, rec
}

// The probe asks every host of every stable route, the routes and domain units, for the
// revision of the instance serving the workload the route leads to; a canary's routes are
// its promotion's.
func TestServedRoutesAreTheStableRoutesWithTheServingRevision(t *testing.T) {
	snap, objects, p, rec := servedFixture()
	got, err := releaseapply.ServedRoutes("app", snap, objects, p, rec)
	want := []routes.Served{{Namespace: "app", Hosts: []string{"b.apps.example.com", "web.apps.example.com", "www.example.com"}, Revision: 2}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("served routes %+v (%v), want %+v", got, err, want)
	}
}

// A route the probe cannot tell about is refused, never left out: a rule of more than hosts,
// more than one service, a service that is not a workload instance, and a route whose last
// Middleware is not its workload's revision Middleware, whose answers never name an instance.
func TestARouteTheProbeCannotTellAboutIsNotProvable(t *testing.T) {
	for what, c := range map[string]struct {
		edit func(route map[string]any)
		want string
	}{
		"a rule of more than hosts": {func(r map[string]any) { r["match"] = "Host(`web.apps.example.com`) && PathPrefix(`/a`)" }, "not hosts alone"},
		"two services": {func(r map[string]any) {
			r["services"] = append(r["services"].([]any), map[string]any{"name": "web-r2"})
		}, "leads to 2 services"},
		"a TraefikService": {func(r map[string]any) {
			r["services"] = []any{map[string]any{"name": "web-r2", "kind": "TraefikService"}}
		}, "not a workload instance"},
		"a Service outside the workloads": {func(r map[string]any) {
			r["services"] = []any{map[string]any{"name": "elsewhere"}}
		}, "not a workload instance"},
		"no revision Middleware last": {func(r map[string]any) {
			r["middlewares"] = []any{map[string]any{"name": "web-revision-r2"}, map[string]any{"name": "web-strip"}}
		}, "does not end with the revision Middleware"},
		"no Middleware": {func(r map[string]any) { delete(r, "middlewares") }, "does not end with the revision Middleware"},
	} {
		snap, objects, p, rec := servedFixture()
		route := objects[2].Manifest["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
		c.edit(route)
		_, err := releaseapply.ServedRoutes("app", snap, objects, p, rec)
		if !errors.Is(err, releaseapply.ErrRouteNotProvable) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want ErrRouteNotProvable saying %q", what, err, c.want)
		}
	}
}

// A serving instance whose revision is not on record has no revision to ask for.
func TestServedRoutesNeedTheServingRevisionOnRecord(t *testing.T) {
	snap, objects, p, _ := servedFixture()
	if _, err := releaseapply.ServedRoutes("app", snap, objects, p, roots.Record{}); err == nil || !strings.Contains(err.Error(), "not on record") {
		t.Fatalf("%v, want the serving root's revision missing from the record", err)
	}
}
