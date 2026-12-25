// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celltest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
	"github.com/getloopscale/loop-runtime/pkg/chartcopy"
)

// ChartWorkingCopy is a copy of chart, in a directory of the test alone, with its file://
// dependencies built and, under a mutant (mutationtest.FilesEnv), its mutated files in
// place. helm dependency build writes into the chart it builds, so it never runs on the chart
// of the repository (pkg/chartcopy, #1503).
func ChartWorkingCopy(t testing.TB, chart string) string {
	t.Helper()
	chart, err := filepath.Abs(chart)
	if err != nil {
		t.Fatal(err)
	}
	// os.MkdirTemp, not t.TempDir: a TestMain renders charts through a testing.TB of its own
	// (the shared API server of deliveryagent), which only provides Cleanup.
	tmp, err := os.MkdirTemp("", "celltest-chart-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	dir, err := chartcopy.Copy(tmp, chart)
	if err != nil {
		t.Fatal(err)
	}
	files, err := mutationtest.MutatedFiles()
	if err != nil {
		t.Fatal(err)
	}
	for original, mutated := range files {
		if !strings.HasPrefix(original, chart+string(filepath.Separator)) {
			continue
		}
		src, err := os.ReadFile(mutated) //nolint:gosec // G304: the mutated copy mutationtest wrote
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(chart, original)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), src, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
