// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The API's runtime stage starts from an Alpine image pinned by digest. Alpine publishes
// security fixes to its package repository before a new base image exists: on 2026-12-02
// alpine:3.23 was still 3.23.8 with libssl3 and libcrypto3 3.5.9-r0, while 3.5.10-r0, which
// fixes CVE-2026-107494 and CVE-2026-124709, was already in the repository. The Trivy gate
// of build-publish.yml refused the image, and staging stopped deploying develop. The stage
// upgrades what the base installed, so a fix published after the digest reaches the image.
func TestTheAPIImageTakesTheOSFixesPublishedAfterItsBase(t *testing.T) {
	dockerfile := readRepoFile(t, "api", "Dockerfile")
	stages := regexp.MustCompile(`(?m)^FROM `).Split(dockerfile, -1)
	runtime := stages[len(stages)-1]

	if !strings.HasPrefix(runtime, "alpine:") {
		t.Fatalf("the runtime stage of api/Dockerfile is no longer Alpine; revisit this test")
	}
	if !regexp.MustCompile(`(?m)^RUN apk upgrade --no-cache( |$)`).MatchString(runtime) {
		t.Errorf("the runtime stage of api/Dockerfile does not run `apk upgrade --no-cache`, so an OS fix published after the pinned base never reaches the image")
	}
}

// The images under infra/images start their runtime stage from the same pinned Alpine and met
// the same CVEs on tag v0.2.0: their develop builds are skipped while nothing in them changes,
// so the first scan in weeks was the release's, and the Trivy gate refused all five
// (busybox 1.37.0-r30, libssl3 and libcrypto3 3.5.9-r0, each fixed in the repository).
func TestEveryAlpineImageTakesTheOSFixesPublishedAfterItsBase(t *testing.T) {
	dirs, err := os.ReadDir(filepath.Join(repoRoot(), "infra", "images"))
	if err != nil {
		t.Fatalf("read infra/images: %v", err)
	}
	checked := 0
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join("infra", "images", dir.Name(), "Dockerfile")
		if _, err := os.Stat(filepath.Join(repoRoot(), path)); err != nil {
			continue
		}
		stages := regexp.MustCompile(`(?m)^FROM `).Split(readRepoFile(t, path), -1)
		runtime := stages[len(stages)-1]
		if !regexp.MustCompile(`^\S*alpine[:@]`).MatchString(runtime) {
			continue
		}
		checked++
		if !regexp.MustCompile(`(?m)^RUN apk upgrade --no-cache( |$)`).MatchString(runtime) {
			t.Errorf("the runtime stage of %s does not run `apk upgrade --no-cache`, so an OS fix published after the pinned base never reaches the image", path)
		}
	}
	if checked == 0 {
		t.Fatal("no Dockerfile under infra/images has an Alpine runtime stage; revisit this test")
	}
}
