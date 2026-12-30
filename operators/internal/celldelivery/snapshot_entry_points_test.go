// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// A snapshot whose IngressRoute names no entry point, or one the cell does not serve tenant
// routes on, is refused before anything of it is written: Traefik attaches a route that
// names none to every entry point it has, the private ones included.
func TestSnapshotWithAnIngressRouteOffTheCellsEntryPointsIsRefused(t *testing.T) {
	cases := map[string]func(spec map[string]any){
		"no entryPoints":                    func(spec map[string]any) { delete(spec, "entryPoints") },
		"entryPoints empty":                 func(spec map[string]any) { spec["entryPoints"] = []any{} },
		"an unknown entry point":            func(spec map[string]any) { spec["entryPoints"] = []any{"traefik"} },
		"a known and an unknown":            func(spec map[string]any) { spec["entryPoints"] = []any{"websecure", "admin"} },
		"an entry point that is not a name": func(spec map[string]any) { spec["entryPoints"] = []any{"web", int64(443)} },
		// Only the cell derives a route on the private preview entry point (#1967).
		"the preview entry point": func(spec map[string]any) { spec["entryPoints"] = []any{cellapi.PreviewEntryPoint} },
	}
	checked := 0
	for file, raw := range fixtures(t) {
		base, err := celldelivery.ParseSnapshot(raw)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		route := slices.IndexFunc(base.Objects, func(o celldelivery.SnapshotObject) bool { return o.Manifest["kind"] == "IngressRoute" })
		if route < 0 {
			continue
		}
		checked++
		for name, mutate := range cases {
			t.Run(file+"/"+name, func(t *testing.T) {
				b, err := celldelivery.EncodeSnapshot(base)
				if err != nil {
					t.Fatal(err)
				}
				s, err := celldelivery.ParseSnapshot(b)
				if err != nil {
					t.Fatal(err)
				}
				mutate(s.Objects[route].Manifest["spec"].(map[string]any))
				b, err = celldelivery.EncodeSnapshot(s)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "entry points") {
					t.Fatalf("%v, want ErrSnapshotInvalid for its entry points", err)
				}
			})
		}
	}
	if checked == 0 {
		t.Fatal("no snapshot fixture holds an IngressRoute")
	}
}

// The admission policy reads the entry points a tenant IngressRoute may name from the
// admission policies chart, and the snapshot check from cellapi: the two lists are the same
// list, so neither the cell's API server nor its operator admits a route the other refuses.
func TestTheAdmissionChartNamesTheCellsEntryPoints(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "charts", "loop-runtime-admission-policies", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		CellDelivery struct {
			IngressEntryPoints []string `json:"ingressEntryPoints"`
			PreviewEntryPoint  string   `json:"previewEntryPoint"`
			InstanceHeader     string   `json:"instanceHeader"`
		} `json:"cellDelivery"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if got, want := values.CellDelivery.IngressEntryPoints, cellapi.IngressEntryPoints(); !slices.Equal(got, want) {
		t.Errorf("cellDelivery.ingressEntryPoints = %q, want cellapi.IngressEntryPoints() = %q", got, want)
	}
	if got := values.CellDelivery.PreviewEntryPoint; got != cellapi.PreviewEntryPoint {
		t.Errorf("cellDelivery.previewEntryPoint = %q, want cellapi.PreviewEntryPoint = %q", got, cellapi.PreviewEntryPoint)
	}
	if got := values.CellDelivery.InstanceHeader; got != cellapi.InstanceHeader {
		t.Errorf("cellDelivery.instanceHeader = %q, want cellapi.InstanceHeader = %q", got, cellapi.InstanceHeader)
	}
}
