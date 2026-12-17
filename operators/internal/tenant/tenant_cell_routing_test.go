// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"fmt"
	"strings"
	"testing"

	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// cellRoutes resolves each cellID to its own client, as the production factory
// resolves each cell to its own cluster.
type cellRoutes map[string]client.Client

func (c cellRoutes) For(_ context.Context, cellID string) (client.Client, error) {
	cl, ok := c[cellID]
	if !ok {
		return nil, fmt.Errorf("no client for cell %q", cellID)
	}
	return cl, nil
}

func cellScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := loopruntimev1.AddToScheme(s); err != nil {
		t.Fatalf("loop-runtime scheme: %v", err)
	}
	return s
}

func pinnedTenant(cellID string) *loopruntimev1.Tenant {
	return &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "tn-pinned", Namespace: "default"},
		Spec: loopruntimev1.TenantSpec{
			CellID: cellID,
			Plan:   loopruntimev1.PlanStarter,
			Environments: []loopruntimev1.TenantEnvironmentEntry{
				{Name: "production", Cluster: "workload", Project: "shop"},
			},
		},
	}
}

// The cell's tenant-priority-classes release creates the classes (getloopscale/loop-runtime#682);
// the operator checks that the tenant's cell holds the class of its plan, on that cell and not
// on the default one, and writes none.
func TestReconcilePriorityClass_ChecksTheTenantCell(t *testing.T) {
	s := cellScheme(t)
	class := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: constants.PriorityClassStarter}, Value: 100}
	cell0 := fake.NewClientBuilder().WithScheme(s).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).WithObjects(class).Build()
	r := &TenantReconciler{RuntimeFactory: cellRoutes{"": cell0, "cell-1": cell1}}

	if err := r.reconcilePriorityClass(context.Background(), pinnedTenant("cell-1")); err != nil {
		t.Fatalf("reconcilePriorityClass on a cell that holds the class: %v", err)
	}
	if err := cell0.Get(context.Background(), client.ObjectKey{Name: constants.PriorityClassStarter}, &schedulingv1.PriorityClass{}); !apierrors.IsNotFound(err) {
		t.Fatalf("PriorityClass must not be written to the default cell, Get err = %v", err)
	}
}

// A cell without the class would refuse the tenant's pods at admission: the step fails, so the
// tenant's environments are not placed there, and the operator does not create the class.
func TestReconcilePriorityClass_FailsOnACellWithoutTheClass(t *testing.T) {
	s := cellScheme(t)
	cell1 := fake.NewClientBuilder().WithScheme(s).Build()
	r := &TenantReconciler{RuntimeFactory: cellRoutes{"cell-1": cell1}}

	err := r.reconcilePriorityClass(context.Background(), pinnedTenant("cell-1"))
	if err == nil {
		t.Fatal("reconcilePriorityClass succeeded on a cell without the class")
	}
	if !strings.Contains(err.Error(), constants.PriorityClassStarter) {
		t.Errorf("error %q does not name the missing class", err)
	}
	var classes schedulingv1.PriorityClassList
	if err := cell1.List(context.Background(), &classes); err != nil {
		t.Fatal(err)
	}
	if len(classes.Items) != 0 {
		t.Errorf("the operator wrote %d PriorityClasses; the cell's chart owns them", len(classes.Items))
	}
}
