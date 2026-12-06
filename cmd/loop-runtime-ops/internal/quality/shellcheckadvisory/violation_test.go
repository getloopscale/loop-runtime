// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package shellcheckadvisory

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
		if errors.Is(err, ErrNothingScanned) || errors.Is(err, ErrViolations) {
			return out, errors.New("a violation was returned as an error instead of on the outcome: " + err.Error())
		}
		return out, err
	}
	return out, out.Violation
}

func TestVerdictIsFailOnlyWhenTheCheckFoundAViolation(t *testing.T) {
	if got := (Outcome{Violation: ErrNothingScanned}).Verdict(); got != verdict.Fail {
		t.Fatalf("with a violation: Verdict() = %v, want FAIL", got)
	}
	if got := (Outcome{}).Verdict(); got != verdict.Pass {
		t.Fatalf("without a violation: Verdict() = %v, want PASS", got)
	}
}

func TestVerdictOfAnAdvisoryRunWithoutShellcheckIsSkip(t *testing.T) {
	if got := (Outcome{Warn: true}).Verdict(); got != verdict.Skip {
		t.Fatalf("shellcheck absent: Verdict() = %v, want SKIP", got)
	}
}
