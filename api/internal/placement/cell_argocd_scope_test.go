// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// Argo CD and Gitea are dependencies of the platform only while a connected cell has
// spec.scope.argocd. The router answers it from the cells it holds, so a change of scope
// counts at its next refresh, without a restart (#1921).

func TestLoadCellsReadsWhetherEachCellUsesArgoCD(t *testing.T) {
	withArgo := clusterCredential("cell-argo", true)
	withArgo.Object["spec"].(map[string]any)["scope"] = map[string]any{"argocd": true, "operators": true}
	withoutArgo := clusterCredential("cell-plain", true)
	withoutArgo.Object["spec"].(map[string]any)["scope"] = map[string]any{"argocd": false, "operators": true}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClusterCredentialGVR: "ClusterCredentialList"},
		withArgo, withoutArgo)

	cells, err := (&K8sCellStore{client: client, namespace: "loop-runtime-system"}).LoadCells(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range cells {
		got[c.CellID] = c.ArgoCD
	}
	if !got["cell-argo"] || got["cell-plain"] {
		t.Errorf("ArgoCD per cell = %v, want cell-argo true and cell-plain false", got)
	}
}

func TestDynamicRouterSaysWhetherAnyCellUsesArgoCD(t *testing.T) {
	store := &fakeCellStore{cells: []CellConfig{{CellID: "cell-a"}, {CellID: "cell-b"}}}
	router := NewDynamicRouter(store, time.Minute, slog.Default())
	refresh := func() {
		t.Helper()
		if err := router.refresh(context.Background()); err != nil {
			t.Fatalf("refresh: %v", err)
		}
	}

	refresh()
	if router.AnyCellUsesArgoCD() {
		t.Error("AnyCellUsesArgoCD = true with no cell that uses Argo CD")
	}

	store.cells = []CellConfig{{CellID: "cell-a"}, {CellID: "cell-b", ArgoCD: true}}
	refresh()
	if !router.AnyCellUsesArgoCD() {
		t.Error("AnyCellUsesArgoCD = false after a refresh found cell-b using Argo CD")
	}

	store.cells = []CellConfig{{CellID: "cell-a"}, {CellID: "cell-b"}}
	refresh()
	if router.AnyCellUsesArgoCD() {
		t.Error("AnyCellUsesArgoCD = true after cell-b stopped using Argo CD")
	}
}
