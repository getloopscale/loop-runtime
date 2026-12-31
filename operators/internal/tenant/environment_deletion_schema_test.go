// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
)

// crdCluster is an API server with the platform CRDs and no controller.
func crdCluster(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("envtest stop: %v", err)
		}
	})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The API records an environment's deletion on the Tenant's delivery block: the epoch and
// revision that key it in the delivery outbox and the cells it waits for. The API server
// stores the record as written and refuses one that names no cell or no key, so the tenant
// controller never reads a deletion it cannot place.
func TestTheTenantKeepsAnEnvironmentsDeletionAndRefusesAnIncompleteOne(t *testing.T) {
	c := crdCluster(t)
	ctx := context.Background()
	tenant := func(name string, deletion *loopruntimev1.EnvironmentDeletion) *loopruntimev1.Tenant {
		block := operatorDeliveryBlock(name, "cell-7")
		block.Deletion = deletion
		return &loopruntimev1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: loopruntimev1.TenantSpec{
				DisplayName: name,
				CellID:      "cell-7",
				Plan:        loopruntimev1.PlanStarter,
				GitOps:      loopruntimev1.GitOpsSpec{RepoName: "loop-runtime-tenant-" + name, Branch: "main"},
				Preview:     loopruntimev1.PreviewSpec{MaxEnvironments: 2, TTLHours: 24},
				Limits: loopruntimev1.ResourceLimits{
					MaxCPU: resource.MustParse("8"), MaxMemory: resource.MustParse("16Gi"),
					MaxStorage: resource.MustParse("50Gi"), MaxBuildConcurrency: 2,
				},
				Environments: []loopruntimev1.TenantEnvironmentEntry{
					{Name: "production", Cluster: "workload", Project: "shop", Delivery: block},
				},
			},
		}
	}

	kept := &loopruntimev1.EnvironmentDeletion{Epoch: 2, Revision: 7, Cells: []string{"cell-7", "cell-8"}}
	if err := c.Create(ctx, tenant("tn-deleting", kept)); err != nil {
		t.Fatalf("a complete deletion is refused: %v", err)
	}
	got := &loopruntimev1.Tenant{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "tn-deleting"}, got); err != nil {
		t.Fatal(err)
	}
	stored := got.Spec.Environments[0].Delivery.Deletion
	if stored == nil || stored.Epoch != 2 || stored.Revision != 7 || len(stored.Cells) != 2 {
		t.Fatalf("the stored deletion is %+v, want %+v", stored, kept)
	}

	for _, tc := range []struct {
		name     string
		deletion *loopruntimev1.EnvironmentDeletion
	}{
		{"no cell", &loopruntimev1.EnvironmentDeletion{Epoch: 2, Revision: 7}},
		{"epoch 0", &loopruntimev1.EnvironmentDeletion{Epoch: 0, Revision: 7, Cells: []string{"cell-7"}}},
		{"revision 0", &loopruntimev1.EnvironmentDeletion{Epoch: 2, Revision: 0, Cells: []string{"cell-7"}}},
		{"a cell named twice", &loopruntimev1.EnvironmentDeletion{Epoch: 2, Revision: 7, Cells: []string{"cell-7", "cell-7"}}},
	} {
		if err := c.Create(ctx, tenant("tn-bad", tc.deletion)); !apierrors.IsInvalid(err) {
			t.Errorf("a deletion with %s: got %v, want Invalid", tc.name, err)
		}
	}
}

// A deletion writes a tombstone on the registration of every cell it waits for, and a cell
// that never had the environment gets a registration that holds only the tombstone: no
// namespace. The tombstone carries the deletion's revision with its epoch.
func TestARegistrationMayHoldOnlyATombstoneKeyedByEpochAndRevision(t *testing.T) {
	c := crdCluster(t)
	ctx := context.Background()
	block := operatorDeliveryBlock("tn-tomb", "cell-8")
	registration := func(name string, tomb *loopruntimev1.EnvironmentTombstone) *loopruntimev1.EnvironmentRegistration {
		return &loopruntimev1.EnvironmentRegistration{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: loopruntimev1.EnvironmentRegistrationSpec{
				Identity: block.Identity, CellID: "cell-8", Epoch: 2,
				ExecutionProfile: block.ExecutionProfile, Limits: block.Limits, References: block.References,
				Tombstone: tomb,
			},
		}
	}

	if err := c.Create(ctx, registration("shop-production", &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 2, DeletedAtRevision: 7})); err != nil {
		t.Fatalf("a registration with only a tombstone is refused: %v", err)
	}
	got := &loopruntimev1.EnvironmentRegistration{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "shop-production"}, got); err != nil {
		t.Fatal(err)
	}
	if tomb := got.Spec.Tombstone; tomb == nil || tomb.DeletedUpToEpoch != 2 || tomb.DeletedAtRevision != 7 {
		t.Fatalf("the stored tombstone is %+v, want epoch 2 at revision 7", tomb)
	}
	if err := c.Create(ctx, registration("shop-staging", &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 2, DeletedAtRevision: -1})); !apierrors.IsInvalid(err) {
		t.Errorf("a tombstone at revision -1: got %v, want Invalid", err)
	}
}
