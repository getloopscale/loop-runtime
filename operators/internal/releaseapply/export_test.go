// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"github.com/getloopscale/loop-runtime/operators/internal/health"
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

// RuleOf is the rule the applier certifies a component of role with, or nil.
func (a *Applier) RuleOf(role health.Role) ComponentRule { return a.rule(role) }

// HealthRetry and HealthRecheck are how soon the effects read the health again.
const (
	HealthRetry   = healthRetry
	HealthRecheck = healthRecheck
)
