// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenancy

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The tenant deletion worker deletes the Tenant CR and waits: the operator's finalizer
// removes the tenant-level resources first, so the CR is not gone until it has.
func TestDeletingATenantCRWaitsForItsFinalizerAndReportsWhenItIsGone(t *testing.T) {
	ctx := context.Background()
	m := newTenantMgr(t)
	tenant := &apiv1.Tenant{ObjectMeta: metav1.ObjectMeta{
		Name: "tn-going", Namespace: tenantNamespace, Finalizers: []string{"runtime.getloopscale.com/tenant"},
	}}
	if err := m.Client.Create(ctx, tenant); err != nil {
		t.Fatalf("create: %v", err)
	}

	for i := range 2 {
		gone, err := m.DeleteTenant(ctx, "tn-going")
		if err != nil || gone {
			t.Fatalf("call %d with the finalizer still set: gone=%v err=%v, want not gone", i+1, gone, err)
		}
	}
	held := getTenant(t, m, "tn-going")
	if held.DeletionTimestamp == nil {
		t.Fatal("the Tenant CR was not deleted")
	}

	held.Finalizers = nil
	if err := m.Client.Update(ctx, held); err != nil {
		t.Fatalf("release the finalizer: %v", err)
	}
	gone, err := m.DeleteTenant(ctx, "tn-going")
	if err != nil || !gone {
		t.Fatalf("after the finalizer: gone=%v err=%v, want gone", gone, err)
	}
}

func TestDeletingATenantThatHasNoCRReportsItGone(t *testing.T) {
	gone, err := newTenantMgr(t).DeleteTenant(context.Background(), "tn-never")
	if err != nil || !gone {
		t.Fatalf("gone=%v err=%v, want gone", gone, err)
	}
}
