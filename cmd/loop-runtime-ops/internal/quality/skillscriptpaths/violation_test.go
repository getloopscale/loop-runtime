// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package skillscriptpaths

import (
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// violationOf folds the check's two channels into one error for the
// assertions in this package: the error when the check could not run,
// otherwise the violation on its outcome. A violation still returned as an
// error breaks the verdict contract, so it is refused, not passed through.
func violationOf(out Outcome, err error) (Outcome, error) {
	if err != nil {
		if errors.Is(err, ErrUnreachableInvocation) || errors.Is(err, ErrSkillsRootMissing) {
			return out, errors.New("a violation was returned as an error instead of on the outcome: " + err.Error())
		}
		return out, err
	}
	if out.Violation != nil {
		return out, out.Violation
	}
	return out, out.Unverified
}

func TestVerdictIsFailOnlyWhenTheCheckFoundAViolation(t *testing.T) {
	if got := (Outcome{Violation: ErrUnreachableInvocation}).Verdict(); got != verdict.Fail {
		t.Fatalf("with a violation: Verdict() = %v, want FAIL", got)
	}
	if got := (Outcome{}).Verdict(); got != verdict.Pass {
		t.Fatalf("without a violation: Verdict() = %v, want PASS", got)
	}
}

func TestVerdictOfAnUninstalledKitIsSkip(t *testing.T) {
	if got := (Outcome{Unverified: ErrSkillsRootMissing}).Verdict(); got != verdict.Skip {
		t.Fatalf("kit not installed: Verdict() = %v, want SKIP", got)
	}
}
