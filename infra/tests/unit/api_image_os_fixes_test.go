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
	if !regexp.MustCompile(`(?m)^RUN (echo "patching OS packages for run \$\{OS_PATCH_RUN\}" && )?apk upgrade --no-cache( |$)`).MatchString(runtime) {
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
		if !regexp.MustCompile(`(?m)^RUN (echo "patching OS packages for run \$\{OS_PATCH_RUN\}" && )?apk upgrade --no-cache( |$)`).MatchString(runtime) {
			t.Errorf("the runtime stage of %s does not run `apk upgrade --no-cache`, so an OS fix published after the pinned base never reaches the image", path)
		}
	}
	if checked == 0 {
		t.Fatal("no Dockerfile under infra/images has an Alpine runtime stage; revisit this test")
	}
}

// `apk upgrade` alone is not enough: build-publish.yml builds with the GitHub Actions cache, and
// BuildKit serves the upgrade layer from it while nothing above the layer changes. On 2026-12-18
// the preprod preflight refused six images built that way with busybox 1.37.0-r33
// (CVE-2026-124747), while Alpine already served 1.37.0-r34. OS_PATCH_RUN takes the run id of
// every publish, so the layer is rebuilt each time and carries the fixes of that day.
func TestTheAlpineOSPatchLayerNeverComesFromTheBuildCache(t *testing.T) {
	paths := []string{filepath.Join("api", "Dockerfile")}
	dirs, err := os.ReadDir(filepath.Join(repoRoot(), "infra", "images"))
	if err != nil {
		t.Fatalf("read infra/images: %v", err)
	}
	for _, dir := range dirs {
		path := filepath.Join("infra", "images", dir.Name(), "Dockerfile")
		if _, err := os.Stat(filepath.Join(repoRoot(), path)); dir.IsDir() && err == nil {
			paths = append(paths, path)
		}
	}
	upgrade := regexp.MustCompile(`(?m)^RUN [^\n]*\$\{OS_PATCH_RUN\}[^\n]*apk upgrade --no-cache`)
	checked := 0
	for _, path := range paths {
		stages := regexp.MustCompile(`(?m)^FROM `).Split(readRepoFile(t, path), -1)
		runtime := stages[len(stages)-1]
		if !regexp.MustCompile(`^\S*alpine[:@]`).MatchString(runtime) {
			continue
		}
		checked++
		arg := strings.Index(runtime, "\nARG OS_PATCH_RUN")
		loc := upgrade.FindStringIndex(runtime)
		if arg < 0 || loc == nil || arg > loc[0] {
			t.Errorf("the runtime stage of %s does not declare ARG OS_PATCH_RUN and use it in the `apk upgrade` RUN, so the build cache can ship packages Alpine already fixed", path)
		}
	}
	if checked == 0 {
		t.Fatal("no Alpine runtime stage found; revisit this test")
	}

	workflow := readRepoFile(t, ".github", "workflows", "build-publish.yml")
	blocks := regexp.MustCompile(`(?m)^\s+build-args: \|\n((?:\s+.+\n)+?)\s+(?:cache-from|# )`).FindAllStringSubmatch(workflow, -1)
	if len(blocks) != 2 {
		t.Fatalf("build-publish.yml has %d build-args blocks, want 2 (the Trivy scan build and the push build)", len(blocks))
	}
	for i, b := range blocks {
		if !strings.Contains(b[1], "OS_PATCH_RUN=${{ github.run_id }}-${{ github.run_attempt }}") {
			t.Errorf("build-args block %d of build-publish.yml does not pass OS_PATCH_RUN with the run id and attempt", i+1)
		}
	}
}
