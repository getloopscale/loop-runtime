// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenancy

import (
	"context"
	"errors"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// deliveredTenant is a tenant with a delivered entry (shop/production) and a GitOps entry
// (shop/staging).
func deliveredTenant(t *testing.T, mgr *TenantCRManager, tenantID string) apiv1.EnvironmentDelivery {
	t.Helper()
	ctx := context.Background()
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	record := apiv1.EnvironmentDelivery{
		Identity:       apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000d3"},
		CellID:         "cell-1",
		PlacementEpoch: 2,
		Hosts:          []string{"b.apps.example"},
	}
	if err := mgr.AddDeliveredEnvironment(ctx, tenantID, "shop", "production", record); err != nil {
		t.Fatal(err)
	}
	if err := mgr.AddEnvironment(ctx, tenantID, "shop", "staging"); err != nil {
		t.Fatal(err)
	}
	return record
}

func entryOf(t *testing.T, mgr *TenantCRManager, tenantID, envName string) apiv1.TenantEnvironmentEntry {
	t.Helper()
	var tenant apiv1.Tenant
	if err := mgr.Client.Get(context.Background(), tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	for _, e := range tenant.Spec.Environments {
		if e.Name == envName {
			return e
		}
	}
	t.Fatalf("the Tenant has no entry %s: %+v", envName, tenant.Spec.Environments)
	return apiv1.TenantEnvironmentEntry{}
}

func TestTenantCRManager_SetEnvironmentDeletionWritesOnlyTheMarker(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-deleted"
	record := deliveredTenant(t, mgr, tenantID)
	marker := apiv1.EnvironmentDeletion{Epoch: 2, Revision: 9, Cells: []string{"cell-0", "cell-1"}}

	delivered, err := mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "production", marker)
	if err != nil || !delivered {
		t.Fatalf("SetEnvironmentDeletion = (%v, %v), want (true, nil)", delivered, err)
	}
	want := record
	want.Deletion = &marker
	if got := entryOf(t, mgr, tenantID, "production").Delivery; !equality.Semantic.DeepEqual(got, &want) {
		t.Errorf("the record is %+v, want %+v: the marker and nothing else", got, want)
	}

	// The same marker again changes nothing; another one is refused, because the deletion's
	// key is fixed once the cells act on it.
	if _, err := mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "production", marker); err != nil {
		t.Errorf("the same marker again = %v, want nil", err)
	}
	other := marker
	other.Revision = 8
	if _, err := mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "production", other); !errors.Is(err, ErrDeletionMarked) {
		t.Errorf("another marker = %v, want ErrDeletionMarked", err)
	}
	if got := entryOf(t, mgr, tenantID, "production").Delivery.Deletion; !equality.Semantic.DeepEqual(got, &marker) {
		t.Errorf("after another marker the record's deletion is %+v, want %+v", got, marker)
	}

	// An entry of a GitOps cell has no record and takes no marker; a missing entry is an error.
	delivered, err = mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "staging", marker)
	if err != nil || delivered {
		t.Errorf("SetEnvironmentDeletion of a GitOps entry = (%v, %v), want (false, nil)", delivered, err)
	}
	if entryOf(t, mgr, tenantID, "staging").Delivery != nil {
		t.Error("the GitOps entry gained a delivery record")
	}
	if _, err := mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "qa", marker); !errors.Is(err, ports.ErrEnvironmentNotFound) {
		t.Errorf("SetEnvironmentDeletion of a missing entry = %v, want ports.ErrEnvironmentNotFound", err)
	}
}

func TestTenantCRManager_AuthorizeDeliveryRoutesLeavesADeletedRecord(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-deleted-hosts"
	deliveredTenant(t, mgr, tenantID)
	marker := apiv1.EnvironmentDeletion{Epoch: 2, Revision: 9, Cells: []string{"cell-1"}}
	if _, err := mgr.SetEnvironmentDeletion(ctx, tenantID, "shop", "production", marker); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.AuthorizeDeliveryRoutes(ctx, tenantID, "shop", "production", []string{"a.apps.example"}, []string{"tls-a"}); !errors.Is(err, ErrDeletionMarked) {
		t.Errorf("AuthorizeDeliveryRoutes of a deleted environment = %v, want ErrDeletionMarked", err)
	}
	got := entryOf(t, mgr, tenantID, "production").Delivery
	if !slices.Equal(got.Hosts, []string{"b.apps.example"}) || !equality.Semantic.DeepEqual(got.Deletion, &marker) {
		t.Errorf("after AuthorizeDeliveryRoutes the record is %+v, want its hosts and its deletion unchanged", got)
	}
}
