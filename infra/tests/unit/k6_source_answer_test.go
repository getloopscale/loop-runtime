// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// The load suite builds only a source the upload answer pins (ch- and the
// digest of the stored archive, with its size and apps):
// performance/k6/scripts/lib/source-answer.test.mjs.
func TestTheLoadSuiteBuildsOnlyASourceTheUploadAnswerPins(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not on PATH; it is a prerequisite for the load suite's tests")
	}
	out, err := exec.Command(node, "--test", filepath.Join(repoRoot(), "infra", "tests", "performance", "k6", "scripts", "lib", "source-answer.test.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("source-answer.test.mjs: %v\n%s", err, out)
	}
}
