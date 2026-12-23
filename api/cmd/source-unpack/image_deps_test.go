// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The clone-runner image (infra/images/clone-runner/Dockerfile) builds this
// command offline from the standard library and the three directories it
// copies. A package outside them, or any module, breaks that build while the
// API still compiles.
func TestTheCommandBuildsFromWhatTheRunnerImageCopies(t *testing.T) {
	copied := []string{
		"github.com/getloopscale/loop-runtime/api/cmd/source-unpack",
		"github.com/getloopscale/loop-runtime/api/internal/archive",
		"github.com/getloopscale/loop-runtime/api/internal/sourcearchive",
	}
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	var outside []string
	for _, p := range strings.Fields(string(out)) {
		if !slices.Contains(copied, p) {
			outside = append(outside, p)
		}
	}
	if len(outside) > 0 {
		t.Fatalf("source-unpack needs packages the runner image does not copy: %v", outside)
	}
}
