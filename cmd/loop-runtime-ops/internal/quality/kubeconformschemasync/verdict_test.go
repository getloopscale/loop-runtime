// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package kubeconformschemasync

import (
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/kubeconformschema"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func TestVerdictIsPassOnlyWithoutDrift(t *testing.T) {
	if got := (Outcome{Schemas: 8}).Verdict(); got != verdict.Pass {
		t.Fatalf("no drift: Verdict() = %v, want PASS", got)
	}
	drifted := Outcome{Drift: []kubeconformschema.Drift{{Kind: kubeconformschema.Stale, Name: "x-runtime.getloopscale.com-v1.json"}}}
	if got := drifted.Verdict(); got != verdict.Fail {
		t.Fatalf("drift: Verdict() = %v, want FAIL", got)
	}
}
