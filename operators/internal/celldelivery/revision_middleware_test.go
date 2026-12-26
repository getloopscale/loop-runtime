// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// A revision whose workload runs under a root of its own, while the routes still lead to the
// confirmed instance: the revision's Middleware is named after its own root and says its own
// revision, and every stable route uses the serving instance's Middleware, beside the serving
// instance's Service, so a response's header names the instance that served it.
func TestTheRevisionHeaderNamesTheServingInstance(t *testing.T) {
	s := readShared(t, "direct-manual")
	p := placementOf(s, "3", "2")
	objs, err := celldelivery.Rewrite(s, p)
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	got := applied(objs)
	own := celldelivery.InstanceName("shop-api-revision", "shop-api-workload-r3")
	mw, ok := got[gkMiddleware][own]
	if !ok {
		t.Fatalf("no Middleware %s among %v", own, got[gkMiddleware])
	}
	value, _, _ := unstructured.NestedString(mw, "spec", "headers", "customResponseHeaders", celldelivery.RevisionHeader)
	if value != "3" {
		t.Fatalf("the Middleware of revision 3's instance writes %s %q, want \"3\"", celldelivery.RevisionHeader, value)
	}
	serving := celldelivery.InstanceName("shop-api-revision", "shop-api-workload-r2")
	service := celldelivery.InstanceName("shop-api", "shop-api-workload-r2")
	routes := 0
	for name, route := range got[gkIngressRoute] {
		list, _, _ := unstructured.NestedSlice(route, "spec", "routes")
		for i, r := range list {
			rule := r.(map[string]any)
			mws, _ := rule["middlewares"].([]any)
			last, _ := mws[len(mws)-1].(map[string]any)
			svc := rule["services"].([]any)[0].(map[string]any)
			if last["name"] != serving || svc["name"] != service {
				t.Fatalf("IngressRoute %s route %d leads to %v through %v, want %s through %s last", name, i, svc["name"], mws, service, serving)
			}
			routes++
		}
	}
	if routes == 0 {
		t.Fatal("no route in the snapshot")
	}
}

// A serving instance with no revision Middleware (Placement.Unrevisioned) is reached without
// one: every stable route drops the reference, keeps the others it has, and still leads to the
// serving instance's Service. Traefik disables a router that names a Middleware it cannot find.
func TestARouteToAnInstanceWithoutRevisionMiddlewareGoesWithoutIt(t *testing.T) {
	s := readShared(t, "direct-manual")
	p := placementOf(s, "3", "2")
	p.Unrevisioned = map[string]bool{"shop-api-workload-r2": true}
	objs, err := celldelivery.Rewrite(s, p)
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	got := applied(objs)
	service := celldelivery.InstanceName("shop-api", "shop-api-workload-r2")
	routes := 0
	for name, route := range got[gkIngressRoute] {
		list, _, _ := unstructured.NestedSlice(route, "spec", "routes")
		for i, r := range list {
			rule := r.(map[string]any)
			mws, _ := rule["middlewares"].([]any)
			for _, m := range mws {
				ref := m.(map[string]any)
				if _, held := got[gkMiddleware][ref["name"].(string)]; !held {
					t.Fatalf("IngressRoute %s route %d names Middleware %v, which the pass does not write", name, i, ref["name"])
				}
			}
			if svc := rule["services"].([]any)[0].(map[string]any); svc["name"] != service {
				t.Fatalf("IngressRoute %s route %d leads to %v, want %s", name, i, svc["name"], service)
			}
			routes++
		}
	}
	if routes == 0 {
		t.Fatal("no route in the snapshot")
	}
}

// A workload's Middleware is only a revision Middleware, and its instance's revision must be
// known: anything else is refused whole.
func TestAWorkloadMiddlewareIsOnlyTheRevisionOne(t *testing.T) {
	s := readShared(t, "direct-manual")
	for name, edit := range map[string]func(m map[string]any){
		"another header too": func(m map[string]any) {
			_ = unstructured.SetNestedField(m, "x", "spec", "headers", "customResponseHeaders", "X-Other")
		},
		"a value of its own": func(m map[string]any) {
			_ = unstructured.SetNestedField(m, "7", "spec", "headers", "customResponseHeaders", celldelivery.RevisionHeader)
		},
		"a request header": func(m map[string]any) {
			_ = unstructured.SetNestedStringMap(m, map[string]string{"X-A": "b"}, "spec", "headers", "customRequestHeaders")
		},
		"another kind of Middleware": func(m map[string]any) {
			_ = unstructured.SetNestedField(m, map[string]any{"maxRequestBodyBytes": int64(1)}, "spec", "buffering")
		},
		"no header": func(m map[string]any) {
			unstructured.RemoveNestedField(m, "spec", "headers")
			_ = unstructured.SetNestedField(m, map[string]any{"maxRequestBodyBytes": int64(1)}, "spec", "buffering")
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := edited(t, s, gkMiddleware, "shop-api-revision", edit)
			if _, err := celldelivery.Rewrite(bad, placementOf(bad, "2", "2")); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
				t.Fatalf("Rewrite answered %v, want ErrSnapshotInvalid", err)
			}
		})
	}
	t.Run("an instance of no known revision", func(t *testing.T) {
		p := placementOf(s, "2", "2")
		p.Revisions = map[string]int64{}
		if _, err := celldelivery.Rewrite(s, p); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
			t.Fatalf("Rewrite answered %v, want ErrSnapshotInvalid", err)
		}
	})
}

// A canary's weighted route, which splits the requests between two instances, never carries a
// revision Middleware, and its stable route keeps the other middlewares the weighted one has.
func TestAWeightedRouteCarriesNoRevisionHeader(t *testing.T) {
	s := readShared(t, "canary-manual")
	bad := edited(t, s, gkIngressRoute, "shop-api-canary", func(m map[string]any) {
		list, _, _ := unstructured.NestedSlice(m, "spec", "routes")
		rule := list[0].(map[string]any)
		mws, _ := rule["middlewares"].([]any)
		rule["middlewares"] = append(mws, map[string]any{"name": "shop-api-revision", "namespace": "loop-runtime-tenant-a-shop-canary-manual"})
		_ = unstructured.SetNestedSlice(m, list, "spec", "routes")
	})
	raw, err := celldelivery.EncodeSnapshot(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(raw); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
		t.Fatalf("a weighted route with the revision Middleware parsed with %v, want ErrSnapshotInvalid", err)
	}
}
