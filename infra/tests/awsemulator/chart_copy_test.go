// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build awsemulator

package awsemulator

import (
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/chartcopy"
)

// chartCopy is a copy of the repository's chart name with its dependencies built, in a
// directory of the test alone: helm dependency build never runs on a chart of the repository
// (pkg/chartcopy, #1503).
func chartCopy(t *testing.T, name string) string {
	t.Helper()
	chart, err := chartcopy.Copy(t.TempDir(), filepath.Join(repoRoot(t), "charts", name))
	if err != nil {
		t.Fatal(err)
	}
	return chart
}
