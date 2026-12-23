// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"encoding/json"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// The barrier reads every Service a routing object leads to, with the namespace each resolves
// to, and every TraefikService and provider name as a reference it cannot resolve.
func TestReferencesReadEveryServiceOfARoutingObject(t *testing.T) {
	ts := func(r string) metav1.GroupVersionResource {
		return metav1.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: r}
	}
	for _, tc := range []struct {
		resource string
		spec     map[string]any
		want     []barrier.ServiceRef
	}{
		{"ingressroutes", map[string]any{"routes": []any{
			map[string]any{"services": []any{ref("web"), ref("api", "namespace", "other")}},
			map[string]any{"services": []any{ref("split", "kind", "TraefikService"), map[string]any{"name": "noop@internal", "kind": "TraefikService"}}},
		}}, []barrier.ServiceRef{
			{Namespace: "app", Name: "web"}, {Namespace: "other", Name: "api"},
			{Namespace: "app", Name: "split", Provider: "TraefikService"}, {Name: "noop", Provider: "internal"},
		}},
		{"traefikservices", map[string]any{
			"weighted":            map[string]any{"services": []any{ref("a")}},
			"highestRandomWeight": map[string]any{"services": []any{ref("b")}},
			"mirroring":           map[string]any{"name": "c", "mirrors": []any{ref("d")}},
			"failover":            map[string]any{"service": ref("e"), "fallback": ref("f")},
		}, []barrier.ServiceRef{
			{Namespace: "app", Name: "a"}, {Namespace: "app", Name: "b"}, {Namespace: "app", Name: "c"},
			{Namespace: "app", Name: "d"}, {Namespace: "app", Name: "e"}, {Namespace: "app", Name: "f"},
		}},
		{"middlewares", map[string]any{"errors": map[string]any{"service": ref("pages")}}, []barrier.ServiceRef{{Namespace: "app", Name: "pages"}}},
		{"middlewares", map[string]any{"tap": map[string]any{
			"request":  map[string]any{"service": ref("recorder")},
			"response": map[string]any{"service": ref("audit", "namespace", "other")},
		}}, []barrier.ServiceRef{{Namespace: "app", Name: "recorder"}, {Namespace: "other", Name: "audit"}}},
		{"middlewares", map[string]any{"headers": map[string]any{}}, []barrier.ServiceRef{}},
	} {
		raw, err := json.Marshal(object("X", "app", "x", tc.spec).Object)
		if err != nil {
			t.Fatal(err)
		}
		got, err := routes.References(ts(tc.resource), raw)
		if err != nil {
			t.Fatalf("%s: %v", tc.resource, err)
		}
		sortRefs := func(r []barrier.ServiceRef) {
			slices.SortFunc(r, func(a, b barrier.ServiceRef) int {
				if a.Name < b.Name {
					return -1
				}
				if a.Name > b.Name {
					return 1
				}
				return 0
			})
		}
		sortRefs(got)
		sortRefs(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: references %+v, want %+v", tc.resource, got, tc.want)
		}
	}
	if got, err := routes.References(metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"}, []byte(`{}`)); err != nil || got != nil {
		t.Errorf("a ConfigMap routes to %v (%v), want nothing", got, err)
	}
	if _, err := routes.References(ts("ingressroutes"), []byte(`{"spec":{"routes":["web"]}}`)); err == nil {
		t.Error("a route that is not an object was read")
	}
}
