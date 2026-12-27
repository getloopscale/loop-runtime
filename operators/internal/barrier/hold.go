// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// InventoryRole is the ClusterRole that lists every namespaced resource. The operator
	// holds it only through the hold of each namespace of an environment, never cluster-wide.
	InventoryRole = "loop-runtime-delivery-operator-inventory"
	// HoldName is the RoleBinding that holds a namespace of an environment: it binds
	// InventoryRole to the operator there.
	HoldName = InventoryRole
	// HoldFinalizer keeps the hold, and so the namespace, until the operator releases it.
	HoldFinalizer = "barrier.runtime.getloopscale.com/absence"
)

// ErrNotHeld: a namespace of the environment has no hold, or one the operator did not make.
var ErrNotHeld = errors.New("the namespace is not held")

// Hold creates the hold of a namespace of the writer's environment, as a write of the
// barrier: the RoleBinding that lets the operator list the namespace, with HoldFinalizer.
// While the hold exists, the namespace controller cannot finalize the namespace, and the
// operator can still list it when it terminates; the operator releases it once the
// environment is drained and nothing is left (Verifier.Verify). An existing hold is kept if it
// binds the inventory to operator alone.
func (w *Writer) Hold(ctx context.Context, namespace string, operator rbacv1.Subject) error {
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: HoldName, Finalizers: []string{HoldFinalizer}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: InventoryRole},
		Subjects:   []rbacv1.Subject{operator},
	}
	_, err := w.Create(ctx, rb)
	if apierrors.IsAlreadyExists(err) {
		existing := &rbacv1.RoleBinding{}
		if err := w.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: HoldName}, existing); err != nil {
			return fmt.Errorf("read the hold of %s: %w", namespace, err)
		}
		return heldBy(existing, operator)
	}
	if err != nil {
		return fmt.Errorf("hold namespace %s: %w", namespace, err)
	}
	return nil
}

// heldBy returns nil if rb is a hold that binds the inventory to operator alone.
func heldBy(rb *rbacv1.RoleBinding, operator rbacv1.Subject) error {
	if err := held(rb); err != nil {
		return err
	}
	if !slices.Equal(rb.Subjects, []rbacv1.Subject{operator}) {
		return fmt.Errorf("%w: %s/%s binds %v, not the operator", ErrNotHeld, rb.Namespace, HoldName, rb.Subjects)
	}
	return nil
}

// held returns nil if rb is a hold: it binds InventoryRole and carries HoldFinalizer and no
// other finalizer. Another finalizer would keep the hold, and so the namespace, stored after
// the operator's release, and nothing the operator decides could end it (#1242).
func held(rb *rbacv1.RoleBinding) error {
	if rb.RoleRef.Kind != "ClusterRole" || rb.RoleRef.Name != InventoryRole || !slices.Equal(rb.Finalizers, []string{HoldFinalizer}) {
		return fmt.Errorf("%w: %s/%s binds %s %s with finalizers %v", ErrNotHeld, rb.Namespace, rb.Name, rb.RoleRef.Kind, rb.RoleRef.Name, rb.Finalizers)
	}
	return nil
}

// HoldAll holds every namespace of the writer's environment, before any other write the
// absence proof has to account for: a hold that exists is kept if it is the operator's, and
// a missing one is created with Hold, a write of the barrier that needs the record open. A
// RoleBinding under the hold's name that is not the operator's hold, or one being deleted,
// is ErrNotHeld, and the caller writes nothing else in the environment.
func (w *Writer) HoldAll(ctx context.Context, namespaces []string, operator rbacv1.Subject) error {
	if operator.Kind == "" || operator.Name == "" {
		return errors.New("barrier: a hold needs the operator's subject")
	}
	for _, ns := range namespaces {
		existing := &rbacv1.RoleBinding{}
		err := w.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: HoldName}, existing)
		switch {
		case apierrors.IsNotFound(err):
			if err := w.Hold(ctx, ns, operator); err != nil {
				return err
			}
			continue
		case err != nil:
			return fmt.Errorf("read the hold of %s: %w", ns, err)
		}
		if err := heldBy(existing, operator); err != nil {
			return err
		}
		if existing.DeletionTimestamp != nil {
			return fmt.Errorf("%w: the hold of %s is being released", ErrNotHeld, ns)
		}
	}
	return nil
}
