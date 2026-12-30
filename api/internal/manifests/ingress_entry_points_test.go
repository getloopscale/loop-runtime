// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"slices"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Every IngressRoute the renderer emits names its entry points, and exactly the ones the cell
// admits: Traefik attaches a route that names none to every entry point it has.
func TestEveryRenderedIngressRouteNamesTheCellsEntryPoints(t *testing.T) {
	want := cellapi.IngressEntryPoints()
	seen := 0
	for name, input := range cellDeliveryModalities() {
		docs, err := RenderDocs(input)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		for _, d := range docs {
			if d.Kind != "IngressRoute" {
				continue
			}
			seen++
			var route struct {
				Spec struct {
					EntryPoints []string `json:"entryPoints"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal([]byte(d.YAML), &route); err != nil {
				t.Fatalf("%s: IngressRoute %s: %v", name, d.Name, err)
			}
			if !slices.Equal(route.Spec.EntryPoints, want) {
				t.Errorf("%s: IngressRoute %s names entry points %q, want %q", name, d.Name, route.Spec.EntryPoints, want)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no modality rendered an IngressRoute")
	}
}
