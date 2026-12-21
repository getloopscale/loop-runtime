// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"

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
	if _, err := h.Applier.Apply(ctx, workload); err != nil {
		return err
	}
	_, err := h.Applier.Apply(ctx, autoscaler)
	return err
}

// ToManual hands spec.replicas from an autoscaler back to the declarative configuration.
// writers are the autoscaler objects to retire (the ScaledObject and the HPA it made, or the
// HPA alone); workload is the desired workload with the manual count.
//
//  1. Each writer is deleted on its UID and resourceVersion, and its absence is read back.
//  2. /scale is read, and the declarative manager takes the current count on condition that
//     the resourceVersion is still the one read. A concurrent change invalidates the read
//     and the step starts again.
//  3. The desired manual count is applied.
func (h *ScaleHandoff) ToManual(ctx context.Context, workload Desired, writers []ObjectRef) error {
	for _, w := range writers {
		live, err := h.Applier.get(ctx, w)
		if err != nil {
			return err
		}
		if live == nil {
			continue
		}
		if err := h.Applier.Delete(ctx, RefOf(live)); err != nil {
			return err
		}
	}
	if h.BeforeTakeover != nil {
		if err := h.BeforeTakeover(ctx); err != nil {
			return err
		}
	}
	_, err := h.Applier.Apply(ctx, workload)
	return err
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
