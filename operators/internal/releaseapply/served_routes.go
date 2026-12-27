// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// ErrRouteNotProvable is returned for a route of the revision the probe cannot tell about.
var ErrRouteNotProvable = errors.New("the probe cannot tell which instance the route serves")

// hostRule is a route rule of hosts alone, as the renderer writes it.
var hostRule = regexp.MustCompile("^Host\\(`([^`]+)`\\)( \\|\\| Host\\(`([^`]+)`\\))*$")
var hostOf = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// ServedRoutes are the routes of the confirmed revision's objects that lead to a workload
// instance: the hosts of every stable route (the routes and domain units; a canary's weighted
// routes are its promotion's) by the workload they lead to, with the revision of the instance
// serving it. A route to anything else of the snapshot, or with a rule the probe cannot ask,
// is ErrRouteNotProvable.
func ServedRoutes(namespace string, snap celldelivery.Snapshot, objects []celldelivery.SnapshotObject, p celldelivery.Placement, rec roots.Record) ([]routes.Served, error) {
	units := map[string]loopruntimev1.OwnershipUnit{}
	for _, r := range snap.Roots {
		units[r.Name] = r.Unit
	}
	// The Service name a route reaches each workload's instance by, and the names of the
	// revision Middlewares of each workload's instances (celldelivery.Rewrite).
	workloadOf := map[string]string{}
	revisionOf := map[string]map[string]bool{}
	for _, o := range objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if units[o.Root] != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		switch {
		case u.GetKind() == "Service" && u.GetAPIVersion() == "v1":
			workloadOf[u.GetName()] = o.Root
		case u.GetKind() == "Middleware":
			if revisionOf[o.Root] == nil {
				revisionOf[o.Root] = map[string]bool{}
			}
			revisionOf[o.Root][u.GetName()] = true
		}
	}
	hosts := map[string][]string{}
	for _, o := range objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if u.GetKind() != "IngressRoute" || (units[o.Root] != loopruntimev1.OwnershipUnitRoutes && units[o.Root] != loopruntimev1.OwnershipUnitDomain) {
			continue
		}
		list, _, _ := unstructured.NestedSlice(o.Manifest, "spec", "routes")
		for i, r := range list {
			route, _ := r.(map[string]any)
			match, _ := route["match"].(string)
			if !hostRule.MatchString(match) {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d matches %q, not hosts alone", ErrRouteNotProvable, u.GetName(), i, match)
			}
			services, _, _ := unstructured.NestedSlice(route, "services")
			if len(services) != 1 {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d leads to %d services", ErrRouteNotProvable, u.GetName(), i, len(services))
			}
			svc, _ := services[0].(map[string]any)
			name, _ := svc["name"].(string)
			kind, _ := svc["kind"].(string)
			workload, ok := workloadOf[name]
			if !ok || (kind != "" && kind != "Service") {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d leads to %s %q, not a workload instance", ErrRouteNotProvable, u.GetName(), i, kind, name)
			}
			// The answer names its instance only through the workload's revision Middleware,
			// the last of the route: a route without it never would, however long the probe
			// asks.
			middlewares, _, _ := unstructured.NestedSlice(route, "middlewares")
			last := ""
			if len(middlewares) > 0 {
				ref, _ := middlewares[len(middlewares)-1].(map[string]any)
				last, _ = ref["name"].(string)
			}
			if !revisionOf[workload][last] {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d does not end with the revision Middleware of workload %s", ErrRouteNotProvable, u.GetName(), i, workload)
			}
			for _, m := range hostOf.FindAllStringSubmatch(match, -1) {
				hosts[workload] = append(hosts[workload], m[1])
			}
		}
	}
	workloads := make([]string, 0, len(hosts))
	for w := range hosts {
		workloads = append(workloads, w)
	}
	sort.Strings(workloads)
	out := make([]routes.Served, 0, len(workloads))
	for _, w := range workloads {
		serving := p.Serving[w]
		revision := rec.Roots[serving].Revision
		if revision <= 0 {
			return nil, fmt.Errorf("releaseapply: workload %s is served by root %s, whose revision is not on record", w, serving)
		}
		hs := slices.Clone(hosts[w])
		slices.Sort(hs)
		out = append(out, routes.Served{Namespace: namespace, Hosts: slices.Compact(hs), Revision: revision})
	}
	return out, nil
}
