// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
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
