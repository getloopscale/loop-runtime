// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenancy

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

func TestTenantCRManager_AddDeliveredEnvironmentWritesTheRecordWithTheEntry(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-delivered"
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	record := apiv1.EnvironmentDelivery{
		Identity:       apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000d1"},
		CellID:         "cell-1",
		PlacementEpoch: 1,
	}
	if err := mgr.AddDeliveredEnvironment(ctx, tenantID, "shop", "production", record); err != nil {
		t.Fatalf("AddDeliveredEnvironment: %v", err)
	}

	var tenant apiv1.Tenant
	if err := mgr.Client.Get(ctx, tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	if len(tenant.Spec.Environments) != 1 || tenant.Spec.Environments[0].Delivery == nil ||
		tenant.Spec.Environments[0].Delivery.Identity != record.Identity {
		t.Fatalf("the Tenant's environments are %+v, want one entry with the delivery record", tenant.Spec.Environments)
	}

	// A second create of the same pair changes nothing, the record included.
	other := record
	other.PlacementEpoch = 2
	if err := mgr.AddDeliveredEnvironment(ctx, tenantID, "shop", "production", other); !errors.Is(err, ports.ErrEnvironmentExists) {
		t.Fatalf("second AddDeliveredEnvironment = %v, want ports.ErrEnvironmentExists", err)
	}
	if err := mgr.Client.Get(ctx, tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	if got := tenant.Spec.Environments[0].Delivery.PlacementEpoch; got != 1 {
		t.Errorf("the record is at epoch %d after the second create, want 1", got)
	}
}

func TestTenantCRManager_AddEnvironmentWritesNoDeliveryRecord(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-gitops"
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	if err := mgr.AddEnvironment(ctx, tenantID, "shop", "production"); err != nil {
		t.Fatalf("AddEnvironment: %v", err)
	}
	var tenant apiv1.Tenant
	if err := mgr.Client.Get(ctx, tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	if d := tenant.Spec.Environments[0].Delivery; d != nil {
		t.Errorf("the entry has the delivery record %+v, want none", d)
	}
}

func TestTenantCRManager_TenantPlacementReadsTheCellAndThePlan(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-placed"
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "team", CellID: "cell-1"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	cellID, plan, err := mgr.TenantPlacement(ctx, tenantID)
	if err != nil || cellID != "cell-1" || plan != "team" {
		t.Errorf("TenantPlacement = (%q, %q, %v), want (cell-1, team, nil)", cellID, plan, err)
	}
	if _, _, err := mgr.TenantPlacement(ctx, "tn-absent"); err == nil {
		t.Error("TenantPlacement of a tenant without a CR returned no error")
	}
}

func TestTenantCRManager_AuthorizeDeliveryRoutesAddsToTheRecordOnly(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-hosts"
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	record := apiv1.EnvironmentDelivery{
		Identity:       apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000d2"},
		CellID:         "cell-1",
		PlacementEpoch: 1,
		Hosts:          []string{"b.apps.example"},
		References:     apiv1.AuthorizedReferences{Secrets: []string{"tls-shop-b"}},
	}
	if err := mgr.AddDeliveredEnvironment(ctx, tenantID, "shop", "production", record); err != nil {
		t.Fatal(err)
	}
	if err := mgr.AddEnvironment(ctx, tenantID, "shop", "staging"); err != nil {
		t.Fatal(err)
	}

	delivered, err := mgr.AuthorizeDeliveryRoutes(ctx, tenantID, "shop", "production", []string{"a.apps.example", "b.apps.example"}, []string{"tls-shop-a", "tls-shop-b"})
	if err != nil || !delivered {
		t.Fatalf("AuthorizeDeliveryRoutes = (%v, %v), want (true, nil)", delivered, err)
	}
	delivered, err = mgr.AuthorizeDeliveryRoutes(ctx, tenantID, "shop", "staging", []string{"a.apps.example"}, []string{"tls-shop-a"})
	if err != nil || delivered {
		t.Fatalf("AuthorizeDeliveryRoutes of a GitOps entry = (%v, %v), want (false, nil)", delivered, err)
	}
	if _, err := mgr.AuthorizeDeliveryRoutes(ctx, tenantID, "shop", "qa", []string{"a.apps.example"}, nil); !errors.Is(err, ports.ErrEnvironmentNotFound) {
		t.Errorf("AuthorizeDeliveryRoutes of a missing entry = %v, want ports.ErrEnvironmentNotFound", err)
	}

	var tenant apiv1.Tenant
	if err := mgr.Client.Get(ctx, tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	for _, e := range tenant.Spec.Environments {
		switch e.Name {
		case "production":
			if !slices.Equal(e.Delivery.Hosts, []string{"a.apps.example", "b.apps.example"}) {
				t.Errorf("production hosts = %v, want both, sorted", e.Delivery.Hosts)
			}
			if !slices.Equal(e.Delivery.References.Secrets, []string{"tls-shop-a", "tls-shop-b"}) {
				t.Errorf("production secrets = %v, want both, sorted", e.Delivery.References.Secrets)
			}
		case "staging":
			if e.Delivery != nil {
				t.Errorf("the GitOps entry gained a delivery record: %+v", e.Delivery)
			}
		}
	}
}

// A deploy whose hosts are all authorized can still bring a Secret the record lacks: the
// record is written for the Secret alone (#1884, where every host was there and no Secret).
func TestTenantCRManager_AuthorizeDeliveryRoutesWritesANewSecretAlone(t *testing.T) {
	ctx := context.Background()
	mgr := newTenantMgr(t)
	const tenantID = "tn-secret"
	if err := mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	if err := mgr.AddDeliveredEnvironment(ctx, tenantID, "shop", "production", apiv1.EnvironmentDelivery{
		Identity: apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000d3"},
		CellID:   "cell-1", PlacementEpoch: 1, Hosts: []string{"a.apps.example"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AuthorizeDeliveryRoutes(ctx, tenantID, "shop", "production", []string{"a.apps.example"}, []string{"tls-shop-a"}); err != nil {
		t.Fatal(err)
	}
	var tenant apiv1.Tenant
	if err := mgr.Client.Get(ctx, tenantKey(tenantID), &tenant); err != nil {
		t.Fatal(err)
	}
	if got := tenant.Spec.Environments[0].Delivery.References.Secrets; !slices.Equal(got, []string{"tls-shop-a"}) {
		t.Errorf("secrets = %v, want [tls-shop-a]", got)
	}
}
