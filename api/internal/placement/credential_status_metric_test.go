// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

func clusterCredential(name string, connected bool) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "runtime.getloopscale.com/v1",
		"kind":       "ClusterCredential",
		"metadata":   map[string]any{"name": name, "namespace": "loop-runtime-system"},
		"spec":       map[string]any{"cellID": name},
		"status":     map[string]any{"connected": connected},
	}}
}

// ClusterCredentialDisconnected read a gauge nothing ever set (#552). A disconnected cell is
// the one LoadCells leaves out of its result, so the gauge has to be written from the list.
func TestLoadCellsPublishesWhetherEachCellIsConnected(t *testing.T) {
	metrics.ClusterCredentialStatus.Reset()
	metrics.ClusterCredentialStatus.WithLabelValues("cell-removed").Set(0)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClusterCredentialGVR: "ClusterCredentialList"},
		clusterCredential("cell-up", true), clusterCredential("cell-down", false))

	cells, err := (&K8sCellStore{client: client, namespace: "loop-runtime-system"}).LoadCells(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || cells[0].CellID != "cell-up" {
		t.Fatalf("cells = %v, want only cell-up", cells)
	}
	if n := testutil.CollectAndCount(metrics.ClusterCredentialStatus); n != 2 {
		t.Fatalf("%d series, want one for each of the two ClusterCredentials that exist", n)
	}
	for cell, want := range map[string]float64{"cell-up": 1, "cell-down": 0} {
		if got := testutil.ToFloat64(metrics.ClusterCredentialStatus.WithLabelValues(cell)); got != want {
			t.Errorf("%s = %v, want %v", cell, got, want)
		}
	}
}

// An Argo CD controller reports argocd_cluster_info only for a cluster it owns. The API
// publishes the server of every cell Argo CD should manage, so an alert finds a cell no
// controller took (#1002).
func TestLoadCellsPublishesTheServerOfEveryCellArgoCDManages(t *testing.T) {
	metrics.ClusterCredentialArgoCDServer.Reset()
	metrics.ClusterCredentialArgoCDServer.WithLabelValues("cell-removed", "https://gone").Set(1)
	managed := clusterCredential("cell-1", true)
	managed.Object["spec"] = map[string]any{"cellID": "cell-1", "apiServer": "https://cell-1.example.com", "scope": map[string]any{"argocd": true}}
	unmanaged := clusterCredential("cell-2", true)
	unmanaged.Object["spec"] = map[string]any{"cellID": "cell-2", "apiServer": "https://cell-2.example.com", "scope": map[string]any{"argocd": false}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClusterCredentialGVR: "ClusterCredentialList"}, managed, unmanaged)

	if _, err := (&K8sCellStore{client: client, namespace: "loop-runtime-system"}).LoadCells(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(metrics.ClusterCredentialArgoCDServer); n != 1 {
		t.Fatalf("%d series, want one: cell-1 is the only cell Argo CD manages", n)
	}
	if got := testutil.ToFloat64(metrics.ClusterCredentialArgoCDServer.WithLabelValues("cell-1", "https://cell-1.example.com")); got != 1 {
		t.Errorf("cell-1 = %v, want 1", got)
	}
}
