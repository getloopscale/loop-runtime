// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The staging deploy moves loop-runtime-api with its core syncs. Before the first of
// them it checks the runner, syncs the clone templates alone on a build cluster that has
// a release, and proves them installed; the first core sync comes only after that.
func TestStagingInstallsTheCloneTemplatesBeforeItMovesTheAPI(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			commands = append(commands, line)
		}
	}
	first := func(what string, match func(string) bool) int {
		t.Helper()
		for i, c := range commands {
			if match(c) {
				return i
			}
		}
		t.Fatalf("taskfiles/staging.yml has no command that %s", what)
		return -1
	}
	runner := first("runs clone-runner-check.sh", func(c string) bool { return strings.Contains(c, "clone-runner-check.sh build ") })
	present := first("asks whether the build cluster has a release", func(c string) bool {
		return strings.Contains(c, "build-release-present.sh build") && strings.Contains(c, "= yes")
	})
	templates := first("syncs the clone templates alone", func(c string) bool {
		return strings.Contains(c, "--selector name=loop-runtime-build-cwts") && strings.Contains(c, "build.helmfile.yaml.gotmpl") && strings.HasSuffix(c, "sync --skip-refresh")
	})
	installed := first("proves the templates before the API", func(c string) bool {
		return strings.Contains(c, "clone-runner-installed-check.sh --before-api build ")
	})
	core := first("syncs core", func(c string) bool {
		return strings.Contains(c, "core.helmfile.yaml.gotmpl") && strings.Contains(c, " sync")
	})
	if !(runner < present && present < templates && templates < installed && installed < core) {
		t.Fatalf("order: runner check %d, release check %d, template sync %d, installed check %d, first core sync %d",
			runner, present, templates, installed, core)
	}
	for _, release := range []string{"build-identities", "argo-workflows", "build-node-profiles"} {
		if !strings.Contains(commands[templates], "--selector name="+release+" ") {
			t.Errorf("the sync before the API leaves out %s, which the workflows the new API submits need (#1376): %q", release, commands[templates])
		}
	}
	if commands[templates+1] != "fi" {
		t.Fatalf("the template sync is not the only command the release check guards: %q", commands[templates+1])
	}
}
