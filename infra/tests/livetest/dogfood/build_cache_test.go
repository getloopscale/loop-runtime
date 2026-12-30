// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// Two notes make two sources (the API reuses images by source) that differ only in the file
// the .dockerignore leaves out of the build context; the same note makes the same bytes.
func TestBundlesWithDifferentNotesDifferOnlyInTheIgnoredFile(t *testing.T) {
	first, err := ProbeAppBundleWithIgnoredNote("cache-reuse", "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := ProbeAppBundleWithIgnoredNote("cache-reuse", "second")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := ProbeAppBundleWithIgnoredNote("cache-reuse", "first")
	if bytes.Equal(first, second) || !bytes.Equal(first, again) {
		t.Fatalf("bundles: different notes equal %v, same note equal %v", bytes.Equal(first, second), bytes.Equal(first, again))
	}
	a, b := bundleFiles(t, first), bundleFiles(t, second)
	if string(a[".dockerignore"]) != ignoredNote+"\n" {
		t.Errorf(".dockerignore = %q, want it to leave out %s", a[".dockerignore"], ignoredNote)
	}
	for name, content := range a {
		if name != ignoredNote && !bytes.Equal(b[name], content) {
			t.Errorf("%s differs between the bundles; only %s may", name, ignoredNote)
		}
	}
	if len(a) != len(b) || bytes.Equal(a[ignoredNote], b[ignoredNote]) {
		t.Errorf("the bundles hold %d and %d files, notes %q and %q", len(a), len(b), a[ignoredNote], b[ignoredNote])
	}
}

func TestAddBundleFilesRefusesAFileTheBundleHas(t *testing.T) {
	bundle, err := ProbeAppBundle("cache-reuse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := addBundleFiles(bundle, map[string][]byte{"package.json": []byte("{}")}); err == nil {
		t.Error("a file the bundle has was replaced")
	}
}

// BuildKit's plain progress names a step once and says CACHED on a line of its own; a step
// it ran has no CACHED line.
func TestBuildKitStepsReadsNamesAndCachedSteps(t *testing.T) {
	lines := []string{
		"#1 [internal] load build definition from Dockerfile",
		"#1 transferring dockerfile: 512B done",
		"#5 importing cache manifest from 172.29.0.1:9597/p/tn-a/proj-0a1b2c3d/app:buildcache",
		"#5 DONE 0.3s",
		"#6 [build 1/4] FROM docker.io/library/node:22@sha256:abc",
		"#7 [build 2/4] WORKDIR /app",
		"#7 CACHED",
		"#8 [build 3/4] COPY . .",
		"#8 CACHED",
		"2026-12-23T10:00:00Z #9 [build 4/4] RUN set -eu; \tif [ -f pnpm-lock.yaml ]; then corepack enable",
		"#9 CACHED\r",
		"#10 [runtime 3/3] COPY --from=build /app /app",
		"#10 DONE 0.4s",
	}
	steps := BuildKitSteps(lines)
	var cached, ran []string
	for _, s := range steps {
		if s.Cached {
			cached = append(cached, s.Name)
		} else {
			ran = append(ran, s.Name)
		}
	}
	wantCached := []string{"[build 2/4] WORKDIR /app", "[build 3/4] COPY . .", "[build 4/4] RUN set -eu; \tif [ -f pnpm-lock.yaml ]; then corepack enable"}
	if !slices.Equal(cached, wantCached) {
		t.Errorf("cached = %q, want %q", cached, wantCached)
	}
	if !slices.Contains(ran, "[runtime 3/3] COPY --from=build /app /app") || slices.Contains(ran, "[internal] load build definition from Dockerfile") == false {
		t.Errorf("ran = %q", ran)
	}
	if got := BuildKitCacheImports(lines); !slices.Equal(got, []string{"172.29.0.1:9597/p/tn-a/proj-0a1b2c3d/app:buildcache"}) {
		t.Errorf("cache imports = %q", got)
	}
}

// A step that ran after it was reported CACHED, and a step of a failed attempt the workflow
// retried, are not cache answers: only the last attempt counts, and a step's last status.
func TestBuildKitStepsKeepsOnlyTheLastAttempt(t *testing.T) {
	lines := []string{
		"#1 [internal] load build definition from Dockerfile",
		"#1 DONE 0.1s",
		"#5 importing cache manifest from registry.test/p/tn-a/proj-0a1b2c3d/app:buildcache",
		"#6 [build 3/4] COPY . .",
		"#6 CACHED",
		"#7 [build 4/4] RUN set -eu; pnpm install",
		"#7 ERROR: process did not complete successfully",
		// The workflow retries the step; BuildKit numbers the vertices again.
		"#1 [internal] load build definition from Dockerfile",
		"#1 DONE 0.1s",
		"#5 importing cache manifest from registry.test/p/tn-a/proj-0a1b2c3d/app:buildcache",
		"#5 ERROR: failed to configure registry cache importer: not found",
		"#6 [build 3/4] COPY . .",
		"#6 DONE 0.2s",
	}

	steps := BuildKitSteps(lines)
	imports := BuildKitCacheImports(lines)

	if len(steps) != 2 || steps[1].Name != "[build 3/4] COPY . ." || steps[1].Cached {
		t.Errorf("steps = %+v, want the retry's two steps with COPY . . not cached", steps)
	}
	if len(imports) != 0 {
		t.Errorf("cache imports = %q, want none: the retry's import failed", imports)
	}
}

// The same vertex reported CACHED and then DONE ran.
func TestBuildKitStepsTakesTheLastStatusOfAStep(t *testing.T) {
	steps := BuildKitSteps([]string{"#6 [build 3/4] COPY . .", "#6 CACHED", "#6 [build 3/4] COPY . .", "#6 DONE 0.2s"})
	if len(steps) != 1 || steps[0].Cached {
		t.Errorf("steps = %+v, want COPY . . not cached", steps)
	}
}

// BuildStageStep finds a build stage step by its position.
func TestBuildStageStepFindsAStepByPosition(t *testing.T) {
	steps := []BuildKitStep{{Name: "[build 3/5] COPY . ."}, {Name: "[build 4/5] RUN set -eu; pnpm install"}, {Name: "[runtime 4/5] EXPOSE 8080"}}
	if s, ok := BuildStageStep(steps, 4); !ok || s.Name != "[build 4/5] RUN set -eu; pnpm install" {
		t.Errorf("BuildStageStep(4) = %+v, %v", s, ok)
	}
	if _, ok := BuildStageStep(steps, 2); ok {
		t.Error("BuildStageStep(2) found a step the build did not name")
	}
}

// An import counts only once its vertex is DONE: one that was canceled or never finished
// is not a cache the build used.
func TestBuildKitCacheImportsNeedTheImportDone(t *testing.T) {
	lines := []string{
		"#5 importing cache manifest from registry.test/p/tn-a/proj-0a1b2c3d/app:buildcache",
		"#5 CANCELED",
		"#6 importing cache manifest from registry.test/p/tn-a/proj-0a1b2c3d/other:buildcache",
		"#7 importing cache manifest from registry.test/p/tn-a/proj-0a1b2c3d/done:buildcache",
		"#7 DONE 0.3s",
	}
	if got := BuildKitCacheImports(lines); !slices.Equal(got, []string{"registry.test/p/tn-a/proj-0a1b2c3d/done:buildcache"}) {
		t.Errorf("cache imports = %q, want only the one that is DONE", got)
	}
}

// The journey's project gets a production environment, whose namespace must fit 63
// characters with the tenant ids the platform issues, tn- and 16 hex characters (#1947).
func TestCacheReuseProjectFitsTheProductionNamespace(t *testing.T) {
	project := CacheReuseProjectName([]byte{0xff, 0xff, 0xff, 0xff})
	tenant := "tn-" + strings.Repeat("f", 16)
	if _, err := naming.Namespace(tenant, project, "production"); err != nil {
		t.Fatalf("project %s of tenant %s: %v", project, tenant, err)
	}
}
