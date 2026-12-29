// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// dev-image.yml builds the dev images of a branch with .github/scripts/dev_images.py, which reads
// the image matrix and the filters of release-artifacts.yml. These tests run the script over a
// scratch repository holding the live release workflow.

package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// devImagesRepo is a scratch repository whose develop holds the live release-artifacts.yml and
// whose HEAD, on a dev branch, adds the given files.
func devImagesRepo(t *testing.T, changed map[string]string) string {
	t.Helper()
	workflow, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "release-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	r := newArtifactsRepo(t, string(workflow))
	r.git("update-ref", "refs/remotes/origin/develop", "HEAD")
	r.git("switch", "-q", "-c", "dev/test")
	r.commit(changed)
	return r.dir
}

func runDevImages(t *testing.T, dir string, args ...string) (map[string]string, error) {
	t.Helper()
	script := filepath.Join(repoRoot(), ".github", "scripts", "dev_images.py")
	cmd := exec.Command("python3", append([]string{script}, args...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	line, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "images=")
	if !ok {
		t.Fatalf("dev_images.py printed %q, not images=<matrix>", out)
	}
	var images []map[string]string
	if err := json.Unmarshal([]byte(line), &images); err != nil {
		t.Fatal(err)
	}
	dockerfiles := map[string]string{}
	for _, image := range images {
		dockerfiles[image["image"]] = image["dockerfile"]
	}
	return dockerfiles, nil
}

// A component names the release image and its Dockerfile, the one staging runs.
func TestADevImageIsBuiltFromTheReleaseDockerfile(t *testing.T) {
	dir := devImagesRepo(t, map[string]string{"README": "changed"})
	got, err := runDevImages(t, dir, "api, cell-operator")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"loopruntime-api": "api/Dockerfile", "loopruntime-cell-operator": "operators/Dockerfile.cell-operator"}
	if len(got) != len(want) || got["loopruntime-api"] != want["loopruntime-api"] || got["loopruntime-cell-operator"] != want["loopruntime-cell-operator"] {
		t.Errorf("dev_images.py api, cell-operator chose %v, want %v", got, want)
	}
}

// Without components, the images whose directories changed since develop are built.
func TestADevBranchBuildsTheImagesItsChangesTouch(t *testing.T) {
	dir := devImagesRepo(t, map[string]string{"infra/images/loop-runtime-ops/notes.txt": "changed"})
	got, err := runDevImages(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["loopruntime-ops"]; !ok || len(got) != 1 {
		t.Errorf("a change under infra/images/loop-runtime-ops built %v, want only loopruntime-ops", got)
	}
}

// A component the release does not build, or a branch that touches no image, builds nothing and
// fails the run instead of publishing an empty matrix.
func TestADevBuildOfNothingFails(t *testing.T) {
	dir := devImagesRepo(t, map[string]string{"README": "changed"})
	if got, err := runDevImages(t, dir, "no-such-component"); err == nil {
		t.Errorf("an unknown component built %v instead of failing", got)
	}
	if got, err := runDevImages(t, dir); err == nil {
		t.Errorf("a branch that touches no image built %v instead of failing", got)
	}
}

// The daily run on main warms the images whose Dockerfile keeps Go's module cache in a cache
// mount, and leaves out the ones that build no Go, whose caches there is nothing to save of.
func TestTheDailyDevImageRunWarmsEveryImageThatCachesGo(t *testing.T) {
	got, err := runDevImages(t, repoRoot(), "--go-cached")
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"loopruntime-api", "loopruntime-cell-operator", "loopruntime-tenant-operator"} {
		if _, ok := got[image]; !ok {
			t.Errorf("the daily run leaves %s cold: it warms %v", image, got)
		}
	}
	for image, dockerfile := range got {
		raw, err := os.ReadFile(filepath.Join(repoRoot(), dockerfile))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "--mount=type=cache,target=/root/go/pkg/mod") {
			t.Errorf("the daily run builds %s, whose %s caches no Go", image, dockerfile)
		}
	}
}

// dev-loop.sh swaps the API and the cell operator together, so a dev build of either builds both.
func TestADevBuildOfTheAPIOrTheCellOperatorBuildsBoth(t *testing.T) {
	dir := devImagesRepo(t, map[string]string{"README": "changed"})
	for _, component := range []string{"api", "cell-operator"} {
		got, err := runDevImages(t, dir, component)
		if err != nil {
			t.Fatal(err)
		}
		_, api := got["loopruntime-api"]
		_, cell := got["loopruntime-cell-operator"]
		if len(got) != 2 || !api || !cell {
			t.Errorf("a dev build of %s chose %v, want loopruntime-api and loopruntime-cell-operator", component, got)
		}
	}
}
