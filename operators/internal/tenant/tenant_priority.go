// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"fmt"

	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/internal/planentitlements"
)

// reconcilePriorityClass checks that the runtime cluster of the tenant's cell holds the
// PriorityClass of the tenant's plan, the class the api renders its app pods with
// (getloopscale/loop-runtime#682).
//
// The operator writes no class. Every cell holds every tenant class from its own helmfile
// (infra/helm/tenant-priority-classes), whatever the plans of its tenants: created here, a
// cell held only the classes of the tenants reconciled on it, and a pod naming a class the
// cell lacks is refused at admission. A missing class fails this step, so the tenant's
// environments are not placed on a cell that would refuse their pods.
//
// ARCH-010: build pods carry no plan priority. They are short-lived and Argo Workflows
// queues them; plan-based priority would starve starter tenants at peak build times.
func (r *TenantReconciler) reconcilePriorityClass(ctx context.Context, tenant *loopruntimev1.Tenant) error {
	name := planentitlements.For(tenant.Spec.Plan).Priority.Name

	runtimeClient, err := r.runtimeClient(ctx, tenant)
	if err != nil {
		return err
	}
	var pc schedulingv1.PriorityClass
	err = runtimeClient.Get(ctx, client.ObjectKey{Name: name}, &pc)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("priorityclass %s is missing on the runtime cluster of cell %q: the cell's tenant-priority-classes release installs it", name, tenant.Spec.CellID)
	}
	if err != nil {
		return fmt.Errorf("priorityclass %s: %w", name, err)
	}

	log.FromContext(ctx).V(1).Info("priorityclass present", "name", name)
	conditions.SetCondition(&tenant.Status.Conditions, conditions.TypePriorityClassReady,
		metav1.ConditionTrue, "PriorityClassReady", "the tenant's cell holds its priority class", tenant.Generation)
	return nil
}
