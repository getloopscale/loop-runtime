// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

func environmentOf(name, tenant string) *loopruntimev1.Environment {
	return &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: constants.NamespacePlatformSystem},
		Spec:       loopruntimev1.EnvironmentCRSpec{TenantRef: loopruntimev1.TenantRef{Name: tenant}},
	}
}

func tenantIn(name, cellID string) *loopruntimev1.Tenant {
	return &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: constants.NamespacePlatformSystem},
		Spec:       loopruntimev1.TenantSpec{CellID: cellID},
	}
}

func requestNames(reqs []reconcile.Request) map[string]bool {
	out := map[string]bool{}
	for _, r := range reqs {
		out[r.Name] = true
	}
	return out
}

func TestADeliveryRecordOnTheTenantReconcilesItsEnvironments(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(environmentTestScheme(t)).WithObjects(
		tenantIn("tn-a", "cell-1"), environmentOf("a-production", "tn-a"), environmentOf("a-staging", "tn-a"),
		environmentOf("b-production", "tn-b")).Build()

	got := requestNames(environmentsOfTenant(c)(context.Background(), tenantIn("tn-a", "cell-1")))
	if len(got) != 2 || !got["a-production"] || !got["a-staging"] {
		t.Errorf("a change to tenant tn-a reconciles %v, want a-production and a-staging", got)
	}
}

func TestACellThatChangesHowItDeliversReconcilesTheEnvironmentsPlacedInIt(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(environmentTestScheme(t)).WithObjects(
		tenantIn("tn-a", "cell-1"), tenantIn("tn-b", "cell-0"),
		environmentOf("a-production", "tn-a"), environmentOf("b-production", "tn-b")).Build()
	cc := &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-1", Namespace: constants.NamespacePlatformSystem},
		Spec:       loopruntimev1.ClusterCredentialSpec{CellID: "cell-1", Delivery: loopruntimev1.CellDeliveryOperator},
	}

	got := requestNames(environmentsOfCell(c)(context.Background(), cc))
	if len(got) != 1 || !got["a-production"] {
		t.Errorf("a change to the credential of cell-1 reconciles %v, want a-production alone", got)
	}
}

func TestTheDeliveryPathIsTheOneTheEntryAndTheCellAgreeOn(t *testing.T) {
	block := &loopruntimev1.TenantEnvironmentEntry{Delivery: &loopruntimev1.EnvironmentDelivery{CellID: "cell-1"}}
	plain := &loopruntimev1.TenantEnvironmentEntry{}
	for _, tt := range []struct {
		name     string
		entry    *loopruntimev1.TenantEnvironmentEntry
		mode     loopruntimev1.CellDelivery
		operator bool
		mismatch bool
	}{
		{"a record in a cell that delivers by operator", block, loopruntimev1.CellDeliveryOperator, true, false},
		{"no record in a GitOps cell", plain, loopruntimev1.CellDeliveryGitOps, false, false},
		{"no entry in a GitOps cell", nil, loopruntimev1.CellDeliveryGitOps, false, false},
		{"a record in a GitOps cell", block, loopruntimev1.CellDeliveryGitOps, false, true},
		{"no record in a cell that delivers by operator", plain, loopruntimev1.CellDeliveryOperator, false, true},
	} {
		operator, err := deliveryPath(tt.entry, "cell-1", tt.mode)
		if operator != tt.operator || (err != nil) != tt.mismatch {
			t.Errorf("%s: operator %v, error %v; want operator %v and a mismatch %v", tt.name, operator, err, tt.operator, tt.mismatch)
		}
	}
}
