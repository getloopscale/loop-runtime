// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The clone-runner image (infra/images/clone-runner/Dockerfile) copies only
// these packages of the repository and fetches the rest from the public Go
// module proxy, with no credential. A package of ours outside the list, or a
// private module, breaks that build while the API still compiles.
func TestTheCommandBuildsFromWhatTheRunnerImageCopiesAndPublicModules(t *testing.T) {
	copied := []string{
		"github.com/getloopscale/loop-runtime/api/cmd/build-object",
		"github.com/getloopscale/loop-runtime/api/internal/objectstore",
	}
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	var outside []string
	for _, p := range strings.Fields(string(out)) {
		if strings.HasPrefix(p, "github.com/getloopscale/") && !slices.Contains(copied, p) {
			outside = append(outside, p)
		}
	}
	if len(outside) > 0 {
		t.Fatalf("build-object needs packages the runner image does not copy, or a private module: %v", outside)
	}
}
