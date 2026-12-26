// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A cell whose releases the cell operator applies has no Argo CD application for a tenant,
// and its write barrier refuses what Argo CD writes in an environment's namespaces. A tenant
// placed there on its own would deploy nowhere, so automatic placement keeps to the cells
// that deliver through GitOps, even when the operator cell is the emptier one.
func TestAutomaticPlacementNeverPicksACellTheOperatorDelivers(t *testing.T) {
	router := &multiCellRouter{cells: []CellConfig{
		{CellID: "cell-a", Delivery: DeliveryGitOps},
		{CellID: "cell-b", Delivery: DeliveryOperator},
	}}
	querier := &fakeQuerier{counts: map[string]int{"cell-a": 10}}

	cellID, err := NewRoundRobinEngine(router, querier, 500).AssignCell(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cellID != "cell-a" {
		t.Fatalf("placed on %q, want cell-a: cell-b is delivered by the operator", cellID)
	}

	var placed []string
	err = NewRoundRobinEngine(router, querier, 500).AssignAndExecute(context.Background(), func(_ context.Context, cellID string) error {
		placed = append(placed, cellID)
		return nil
	})
	if err != nil || len(placed) != 1 || placed[0] != "cell-a" {
		t.Fatalf("AssignAndExecute placed on %v (%v), want only cell-a", placed, err)
	}
}

// A cell whose delivery placement does not know is no GitOps cell either: an unknown value
// is never read as the old path.
func TestAutomaticPlacementRefusesWhenNoCellDeliversThroughGitOps(t *testing.T) {
	router := &multiCellRouter{cells: []CellConfig{
		{CellID: "cell-a", Delivery: DeliveryOperator},
		{CellID: "cell-b", Delivery: "Carrier pigeon"},
	}}

	_, err := NewRoundRobinEngine(router, &fakeQuerier{}, 500).AssignCell(context.Background())
	if !errors.Is(err, ErrNoCellAvailable) {
		t.Fatalf("err = %v, want ErrNoCellAvailable", err)
	}
}

// The cell's delivery comes from its ClusterCredential, the record the API discovers the cell
// from. The CRD defaults an absent spec.delivery to GitOps, and the reader agrees with it.
func TestLoadCellsReadsHowEachCellIsDelivered(t *testing.T) {
	operator := clusterCredential("cell-operator", true)
	operator.Object["spec"].(map[string]any)["delivery"] = "Operator"
	gitops := clusterCredential("cell-gitops", true)
	gitops.Object["spec"].(map[string]any)["delivery"] = "GitOps"
	unset := clusterCredential("cell-unset", true)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClusterCredentialGVR: "ClusterCredentialList"},
		operator, gitops, unset)

	cells, err := (&K8sCellStore{client: client, namespace: "loop-runtime-system"}).LoadCells(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]CellDelivery{}
	for _, c := range cells {
		got[c.CellID] = c.Delivery
	}
	want := map[string]CellDelivery{"cell-operator": DeliveryOperator, "cell-gitops": DeliveryGitOps, "cell-unset": DeliveryGitOps}
	for id, d := range want {
		if got[id] != d {
			t.Errorf("%s delivery = %q, want %q", id, got[id], d)
		}
	}
}
