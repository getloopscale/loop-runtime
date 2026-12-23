// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"slices"
	"testing"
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
