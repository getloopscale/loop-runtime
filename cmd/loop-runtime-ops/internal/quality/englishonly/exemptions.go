// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package englishonly

// Exemptions live here and never in comments: the gate does not read comments.
// Each entry states why the Portuguese must stay, in at least minReasonWords
// words. The legitimate cases are copy whose language is a product
// requirement, verbatim quotations, and fixtures that must be Portuguese to
// exercise what they test.

// exemptFiles are files whose strings, keys and values are not judged.
var exemptFiles = map[string]string{
	"cmd/loop-runtime-ops/internal/quality/englishonly/check_test.go":  "fixtures must be Portuguese to exercise the gate",
	"cmd/loop-runtime-ops/internal/quality/englishonly/detect_test.go": "fixtures must be Portuguese to exercise the detector",
	"cmd/loop-runtime-ops/internal/quality/englishonly/names_test.go":  "fixtures must be Portuguese to exercise the name check",
	"api/internal/secrets/secretshttp/secrets_backend_error_test.go":   "verbatim quote of the issue #138 report in a failure message",
}

// exemptIdentifiers are Go identifiers kept by name, keyed "path#Identifier".
var exemptIdentifiers = map[string]string{}
