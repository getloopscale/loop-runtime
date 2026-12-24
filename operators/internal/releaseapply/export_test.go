// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

// The schema table helpers, for the tests of package releaseapply_test.
var (
	ParseFieldSince  = parseFieldSince
	RequiredSchema   = requiredSchema
	KnownSchema      = knownSchema
	FieldSince       = fieldSince
	RecordStatusWith = recordStatus

	ErrUnknownStatusField = errUnknownStatusField
)
