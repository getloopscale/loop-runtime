// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// .github/actions/mirror-prod-image copies a service's published image by digest into the
// single host production's ECR. Its mirror_image.py tests run here, where CI runs the infra
// tests: a copy that lands another digest, or overwrites an immutable tag, must fail the
// publish.
func TestMirrorProdImageCopiesByDigestAndRefusesAnotherDigest(t *testing.T) {
	dir := filepath.Join(repoRoot(), ".github", "actions", "mirror-prod-image")
	out, err := exec.Command("python3", "-I", "-m", "unittest", "discover", "-s", dir, "-p", "test_*.py", "-v").CombinedOutput()
	if err != nil {
		t.Fatalf("mirror_image.py tests failed: %v\n%s", err, out)
	}
}
