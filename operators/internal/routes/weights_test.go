// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

// rawWeighted is a replica's runtime configuration with TraefikService app/split weighing its
// children as weights says (child name to weight, nil for none), each child built from the
// Service of the same name, under safe names.
func rawWeighted(t *testing.T, weights map[string]*int64, mutate func(map[string]any)) []byte {
	t.Helper()
	var children []any
	services := map[string]any{}
	for svc, w := range weights {
		key := "app-split-wrr-" + svc
		child := map[string]any{"name": key}
		if w != nil {
			child["weight"] = *w
		}
		children = append(children, child)
		services[key+"@kubernetescrd"] = map[string]any{"status": "enabled", "loadBalancer": map[string]any{},
			"metadata": map[string]any{"kubernetes": map[string]any{"sources": []any{
				map[string]any{"version": "v1", "kind": "Service", "namespace": "app", "name": svc},
				map[string]any{"group": "traefik.io", "version": "v1alpha1", "kind": "TraefikService", "namespace": "app", "name": "split", "path": "/spec/weighted/services/0"},
			}}}}
	}
	services["app-split@kubernetescrd"] = map[string]any{"status": "enabled", "weighted": map[string]any{"services": children},
		"metadata": map[string]any{"kubernetes": map[string]any{"sources": []any{
			map[string]any{"group": "traefik.io", "version": "v1alpha1", "kind": "TraefikService", "namespace": "app", "name": "split", "path": "/spec"},
		}}}}
	c := map[string]any{"services": services}
	if mutate != nil {
		mutate(services)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func ptr(v int64) *int64 { return &v }

// A replica serves the weights of the TraefikService's children by the Service each child was
// built from, a child of weight zero included, whatever Traefik named the children.
func TestServedWeightsGoByTheServicesOfTheChildren(t *testing.T) {
	raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, nil)
	got, err := servedWeights(raw, "app", "split")
	if err != nil || !maps.Equal(got, map[string]int64{"srv-r1": 80, "srv-r2": 20}) {
		t.Fatalf("servedWeights = %v, %v; want srv-r1 80 and srv-r2 20", got, err)
	}
	raw = rawWeighted(t, map[string]*int64{"srv-r1": ptr(100), "srv-r2": ptr(0)}, nil)
	if got, err := servedWeights(raw, "app", "split"); err != nil || got["srv-r2"] != 0 || len(got) != 2 {
		t.Fatalf("servedWeights = %v, %v; want srv-r2 at 0 among two", got, err)
	}
	// Traefik weighs a child without a weight 1.
	raw = rawWeighted(t, map[string]*int64{"srv-r1": nil}, nil)
	if got, err := servedWeights(raw, "app", "split"); err != nil || got["srv-r1"] != 1 {
		t.Fatalf("servedWeights = %v, %v; want srv-r1 at 1", got, err)
	}
}

// A replica that has not built the weighted service, built it disabled, or built a child it
// cannot tie to one Service serves nothing the canary can certify.
func TestReplicaThatCannotShowItsWeightsServesNone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"no weighted service", func(s map[string]any) { delete(s, "app-split@kubernetescrd") }, "no weighted service built"},
		{"disabled", func(s map[string]any) { s["app-split@kubernetescrd"].(map[string]any)["status"] = "disabled" }, "is disabled"},
		{"child not built", func(s map[string]any) { delete(s, "app-split-wrr-srv-r1@kubernetescrd") }, "names a service app-split-wrr-srv-r1 it did not build"},
		{"child of no Service", func(s map[string]any) {
			s["app-split-wrr-srv-r1@kubernetescrd"].(map[string]any)["metadata"] = map[string]any{}
		}, "was not built from one Service"},
		{"another TraefikService", func(s map[string]any) {
			s["app-split@kubernetescrd"].(map[string]any)["metadata"].(map[string]any)["kubernetes"].(map[string]any)["sources"].([]any)[0].(map[string]any)["name"] = "other"
		}, "no weighted service built"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := rawWeighted(t, map[string]*int64{"srv-r1": ptr(80), "srv-r2": ptr(20)}, tc.mutate)
			got, err := servedWeights(raw, "app", "split")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("servedWeights = %v, %v; want an error with %q", got, err, tc.want)
			}
		})
	}
}
