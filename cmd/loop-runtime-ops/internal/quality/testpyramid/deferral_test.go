// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package testpyramid

import (
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func TestTheDeferLabelSkipsTheRatchet(t *testing.T) {
	d, ok := Deferral("bug, pyramid-defer ,docs")

	if !ok || d.Verdict() != verdict.Skip {
		t.Fatalf("Deferral = (%v, %v), want a Skip", d.Verdict(), ok)
	}
}

func TestOtherLabelsDoNotDefer(t *testing.T) {
	if _, ok := Deferral("bug,pyramid-deferred"); ok {
		t.Fatal("only the exact label defers")
	}
}

func TestARefreezeIsAPass(t *testing.T) {
	if got := (Refrozen{Total: 3}).Verdict(); got != verdict.Pass {
		t.Fatalf("Verdict() = %v, want PASS", got)
	}
}
