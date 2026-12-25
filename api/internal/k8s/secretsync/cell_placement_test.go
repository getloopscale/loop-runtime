// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secretsync

import (
	"context"
	"errors"
	"testing"

	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// fixedCell is a TenantCellLookup that places every tenant on one cell.
type fixedCell string

func (c fixedCell) GetTenantCellID(context.Context, string) (string, error) { return string(c), nil }

type failingCellLookup struct{}

func (failingCellLookup) GetTenantCellID(context.Context, string) (string, error) {
	return "", errors.New("cell store unreachable")
}

// The manager holds a client for ONE runtime cluster. A tenant placed on
// another cell has its namespace elsewhere, so writing its ExternalSecret here
// would create an object nothing reads: the manager must refuse, and must do
// so before touching either cluster.
func newPlacedManager(lookup TenantCellLookup) (*SecretK8sManager, *dynamicfake.FakeDynamicClient) {
	dyn := newRuntimeFake()
	return &SecretK8sManager{
		runtimeDynamic: dyn, tenantCells: lookup, runtimeCellID: "cell-0",
	}, dyn
}

func TestCreateSecretRefusesATenantPlacedOnAnotherCell(t *testing.T) {
	// Arrange
	mgr, dyn := newPlacedManager(fixedCell("cell-1"))

	// Act
	err := mgr.CreateSecret(context.Background(), ports.SecretRef{TenantID: "tn-1", Project: "shop", Environment: "production", App: "api", Name: "KEY"})

	// Assert
	if !errors.Is(err, ErrTenantCellNotServed) {
		t.Fatalf("err = %v, want ErrTenantCellNotServed", err)
	}
	if n := len(dyn.Actions()); n != 0 {
		t.Errorf("refused write still reached a cluster (%d actions)", n)
	}
}

func TestDeleteSecretRefusesATenantPlacedOnAnotherCell(t *testing.T) {
	mgr, dyn := newPlacedManager(fixedCell("cell-1"))

	err := mgr.DeleteSecret(context.Background(), ports.SecretRef{TenantID: "tn-1", Project: "shop", Environment: "production", App: "api", Name: "KEY"})

	if !errors.Is(err, ErrTenantCellNotServed) {
		t.Fatalf("err = %v, want ErrTenantCellNotServed", err)
	}
	if n := len(dyn.Actions()); n != 0 {
		t.Errorf("refused delete still reached a cluster (%d actions)", n)
	}
}

func TestCreateSecretFailsWhenTheTenantCellCannotBeRead(t *testing.T) {
	mgr, dyn := newPlacedManager(failingCellLookup{})

	err := mgr.CreateSecret(context.Background(), ports.SecretRef{TenantID: "tn-1", Project: "shop", Environment: "production", App: "api", Name: "KEY"})

	if err == nil {
		t.Fatal("CreateSecret wrote a secret without knowing which cell the tenant is on")
	}
	if len(dyn.Actions()) != 0 {
		t.Error("ExternalSecret written before placement was known")
	}
}

func TestCreateSecretWritesForATenantOnTheServedCell(t *testing.T) {
	mgr, dyn := newPlacedManager(fixedCell("cell-0"))

	err := mgr.CreateSecret(context.Background(), ports.SecretRef{TenantID: "tn-1", Project: "shop", Environment: "production", App: "api", Name: "KEY"})

	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if !wroteExternalSecret(dyn.Actions()) {
		t.Error("no ExternalSecret written for a tenant on the served cell")
	}
}

// wroteExternalSecret reports a create or update of an ExternalSecret among actions: a list
// alone writes nothing.
func wroteExternalSecret(actions []k8stesting.Action) bool {
	for _, action := range actions {
		if action.GetResource() == externalSecretGVR && (action.GetVerb() == "create" || action.GetVerb() == "update") {
			return true
		}
	}
	return false
}
