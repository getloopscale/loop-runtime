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
