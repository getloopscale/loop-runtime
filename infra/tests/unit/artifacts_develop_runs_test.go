// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"testing"
)

// A develop run builds only the images its push changed, so cancelling it when a newer
// push arrives loses those images: the newer run sees none of the older changes, and
// staging keeps deploying an image older than the code (#406). Develop runs queue.
func TestArtifactsNeverCancelsADevelopRun(t *testing.T) {
	workflow := readRepoFile(t, ".github", "workflows", "release-artifacts.yml")
	m := regexp.MustCompile(`(?m)^concurrency:\n(?:[ \t]+.*\n)*?[ \t]+cancel-in-progress:[ \t]*([^\n#]+)`).FindStringSubmatch(workflow)
	if m == nil {
		t.Fatal("release-artifacts.yml declares no cancel-in-progress under its top-level concurrency")
	}
	if got := regexp.MustCompile(`\s+$`).ReplaceAllString(m[1], ""); got != "false" {
		t.Errorf("cancel-in-progress = %q, want false: a cancelled develop run never builds the images its push changed", got)
	}
}
