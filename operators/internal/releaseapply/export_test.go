// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

// The schema table helpers, for the tests of package releaseapply_test.
var (
	ParseFieldSince  = parseFieldSince
	RequiredSchema   = requiredSchema
	KnownSchema      = knownSchema
	FieldSince       = fieldSince
	RecordStatusWith = recordStatus

	ErrUnknownStatusField = errUnknownStatusField
)

// SetupWithOptions registers r as SetupWithManager does, with the controller options of a
// test (a queue that records what the watch adds).
func (r *Reconciler) SetupWithOptions(mgr ctrl.Manager, opts controller.Options) error {
	return r.setupWithManager(mgr, opts)
}

// NextStep is the requeue of a step after its own status write.
const NextStep = nextStep

// PendingRetry is how long the effects wait for an open attempt to end.
const PendingRetry = pendingRetry

// RuleOf is the rule the applier certifies a component of role with, or nil.
func (a *Applier) RuleOf(role health.Role) ComponentRule { return a.rule(role) }

// HealthRetry and HealthRecheck are how soon the effects read the health again.
const (
	HealthRetry   = healthRetry
	HealthRecheck = healthRecheck
)

// Serve sets what the routers must serve for c's routes to be proven (Component.serve).
func (c *Component) Serve(namespace string, snap celldelivery.Snapshot, objects []celldelivery.SnapshotObject, p celldelivery.Placement,
	rec roots.Record, routeRoots []string, previewPort string) error {
	return c.serve(namespace, snap, objects, p, rec, routeRoots, previewPort)
}

// KeepSnapshot writes the release's snapshot to a slot as the effects of a candidate do.
func (a *Applier) KeepSnapshot(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, rec roots.Record) error {
	return a.keepSnapshot(ctx, w, release, rec)
}
