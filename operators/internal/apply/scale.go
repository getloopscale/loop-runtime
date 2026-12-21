// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"fmt"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ScaleHandoff moves spec.replicas of a workload between the operator and an autoscaler
// without the count ever falling to the default of one replica (plan section 6.2, B7).
type ScaleHandoff struct {
	Applier *Applier
	// BeforeTakeover runs between the read of /scale and the write that takes the value
	// over. Tests use it to change the count concurrently.
	BeforeTakeover func(ctx context.Context) error
	// Restarts counts the takeovers a concurrent change invalidated.
	Restarts int
}

// ToAutoscaler hands spec.replicas from the declarative configuration to an autoscaler.
// workload is the desired workload without spec.replicas; autoscaler is the HPA or the
// ScaledObject that will own the count.
//
//  1. ManagerScaleHandoff applies the current count, sharing the field with the declarative
//     manager.
//  2. The autoscaler is created.
//  3. The declarative configuration drops spec.replicas. The field stays, held by the
//     handoff manager, until the autoscaler writes another value and takes it.
func (h *ScaleHandoff) ToAutoscaler(ctx context.Context, workload, autoscaler Desired) error {
	_, declared, err := unstructured.NestedFieldNoCopy(workload.Object.Object, "spec", "replicas")
	if err != nil {
		return fmt.Errorf("scale handoff: %w", err)
	}
	if declared {
		return errors.New("scale handoff: the workload handed to an autoscaler must not declare spec.replicas")
	}
	a := h.Applier
	ref := RefOf(workload.Object)
	live, err := a.get(ctx, ref)
	if err != nil {
		return err
	}
	if live == nil {
		return fmt.Errorf("scale handoff: %s does not exist", ref)
	}
	replicas, found, err := unstructured.NestedInt64(live.Object, "spec", "replicas")
	if err != nil || !found {
		return fmt.Errorf("scale handoff: %s has no spec.replicas to hand over (found %v): %v", ref, found, err)
	}

	hold := &unstructured.Unstructured{}
	hold.SetGroupVersionKind(ref.GVK)
	hold.SetNamespace(ref.Namespace)
	hold.SetName(ref.Name)
	hold.SetResourceVersion(live.GetResourceVersion())
	if err := unstructured.SetNestedField(hold.Object, replicas, "spec", "replicas"); err != nil {
		return fmt.Errorf("scale handoff: %w", err)
	}
	op := a.newOperation(OpApply, ref)
	if err := a.Journal.Begin(ctx, op); err != nil {
		return err
	}
	if err := a.Writer.Apply(WithAuditID(ctx, op.ID), client.ApplyConfigurationFromUnstructured(hold),
		client.FieldOwner(ManagerScaleHandoff)); err != nil {
		return a.writeError(ref, err)
	}
	if err := a.Journal.Complete(ctx, op.ID); err != nil {
		return err
	}
	if !HoldsApply(hold, ManagerScaleHandoff) {
		return fmt.Errorf("scale handoff: %s does not list %s after the apply", ref, ManagerScaleHandoff)
	}

	if _, err := a.Apply(ctx, autoscaler); err != nil {
		return fmt.Errorf("scale handoff: autoscaler: %w", err)
	}
	if _, err := a.Apply(ctx, workload); err != nil {
		return fmt.Errorf("scale handoff: workload without replicas: %w", err)
	}
	return nil
}

// ToManual hands spec.replicas from an autoscaler back to the declarative configuration.
// writers are the autoscaler objects to retire (the ScaledObject and the HPA it made, or the
// HPA alone); workload is the desired workload with the manual count.
//
//  1. Each writer is deleted on its UID and resourceVersion, and its absence is read back.
//  2. /scale is read. The declarative manager applies the workload with the manual count,
//     forced, on condition that the resourceVersion is still the one read. Server side apply
//     moves a field to the forcing manager only where the values differ, so the force goes
//     with the new count; the dry run before it admits a conflict on spec.replicas alone. A
//     concurrent change invalidates the read and the step starts again.
func (h *ScaleHandoff) ToManual(ctx context.Context, workload Desired, writers []ObjectRef) error {
	a := h.Applier
	if _, declared, err := unstructured.NestedInt64(workload.Object.Object, "spec", "replicas"); err != nil || !declared {
		return fmt.Errorf("scale handoff: the workload taken back must declare spec.replicas (%v)", err)
	}
	for _, w := range writers {
		if err := h.retire(ctx, w); err != nil {
			return err
		}
	}

	ref := RefOf(workload.Object)
	for {
		// The unstructured client reads a subresource into an unstructured object only.
		scale := &unstructured.Unstructured{}
		scale.SetGroupVersionKind(autoscalingv1.SchemeGroupVersion.WithKind("Scale"))
		target := &unstructured.Unstructured{}
		target.SetGroupVersionKind(ref.GVK)
		target.SetNamespace(ref.Namespace)
		target.SetName(ref.Name)
		if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, target); err != nil {
			return fmt.Errorf("scale handoff: read %s: %w", ref, err)
		}
		if err := a.Writer.SubResource("scale").Get(ctx, target, scale); err != nil {
			return fmt.Errorf("scale handoff: read /scale of %s: %w", ref, err)
		}
		if h.BeforeTakeover != nil {
			if err := h.BeforeTakeover(ctx); err != nil {
				return err
			}
		}
		take := declarative(a.stamp(workload.Object), workload.CreateOnly)
		take.SetResourceVersion(scale.GetResourceVersion())
		err := a.onlyReplicasConflict(ctx, take, ref)
		if err == nil {
			err = a.applyDeclarative(ctx, take, ref, true)
		}
		var pre *PreconditionError
		if errors.As(err, &pre) {
			h.Restarts++
			continue
		}
		if err != nil {
			return fmt.Errorf("scale handoff: take over the count of %s: %w", ref, err)
		}
		return nil
	}
}

// retirePoll and retireWait bound the wait for a retired writer to disappear. Foreground
// deletion keeps the object, marked, until the garbage collector removes its finalizer.
const (
	retirePoll = 200 * time.Millisecond
	retireWait = time.Minute
)

// retire deletes one writer on the identity read now and waits until it is gone.
func (h *ScaleHandoff) retire(ctx context.Context, w ObjectRef) error {
	a := h.Applier
	live, err := a.get(ctx, w)
	if err != nil {
		return err
	}
	if live == nil {
		return nil
	}
	if live.GetDeletionTimestamp() == nil {
		if err := a.Delete(ctx, RefOf(live)); err != nil {
			return fmt.Errorf("scale handoff: retire %s: %w", w, err)
		}
	}
	deadline := time.Now().Add(retireWait)
	for {
		gone, err := a.get(ctx, w)
		if err != nil {
			return err
		}
		if gone == nil || gone.GetUID() != live.GetUID() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("scale handoff: %s still present %s after its delete", w, retireWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retirePoll):
		}
	}
}

// onlyReplicasConflict dry-runs cfg without force and accepts a field conflict only on
// spec.replicas, the one field the type matrix lets the operator take over here. Any other
// conflict is returned, so the forced write that follows can never take it silently.
func (a *Applier) onlyReplicasConflict(ctx context.Context, cfg *unstructured.Unstructured, ref ObjectRef) error {
	dry := cfg.DeepCopy()
	err := a.Writer.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry),
		client.FieldOwner(ManagerDeclarative), client.DryRunAll)
	if err == nil {
		return nil
	}
	werr := a.writeError(ref, err)
	var conflict *ConflictError
	if !errors.As(werr, &conflict) {
		return werr
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return werr
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Type == metav1.CauseTypeFieldManagerConflict && cause.Field != ".spec.replicas" {
			return werr
		}
	}
	return nil
}
