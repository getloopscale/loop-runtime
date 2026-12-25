// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celltest_test

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/pkg/chartcopy"
)

// renderers is how many test processes render the same chart at once in
// TestHelmTemplateNeverWritesTheRepositoryChart: more than the mutants of a package run in
// parallel.
const renderers = 8

func TestHelmTemplateRendersTheCRDChart(t *testing.T) {
	for range 3 {
		crds := 0
		for _, obj := range celltest.HelmTemplate(t, "crds", filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")) {
			if obj.GetKind() == "CustomResourceDefinition" {
				crds++
			}
		}
		if crds == 0 {
			t.Fatal("the loop-runtime-crds chart rendered no CustomResourceDefinition")
		}
	}
}

// Test processes render the charts of the repository in parallel, one per mutant and one per
// package: none of them may write in a chart directory of the repository, since another may be
// reading it (#1503). Several copies of this test binary render the same chart at once, with a
// chart cache none of them has filled yet, and every one succeeds while the chart and its
// dependency stay as they were.
func TestHelmTemplateNeverWritesTheRepositoryChart(t *testing.T) {
	chart := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")
	common := filepath.Join(celltest.ChartsDir(), "loop-runtime-common")
	before := snapshot(t, chart, common)
	cache := t.TempDir()

	var wg sync.WaitGroup
	errs := make([]error, renderers)
	for i := range renderers {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelmTemplateRendersTheCRDChart$", "-test.count=1") //nolint:gosec // G204: this test binary
			cmd.Env = append(os.Environ(), chartcopy.CacheEnv+"="+cache)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs[i] = fmt.Errorf("renderer %d: %w:\n%s", i, err, out)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if after := snapshot(t, chart, common); after != before {
		t.Errorf("rendering wrote in the repository's chart directories:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// snapshot lists every entry under dirs with its size, mode and modification time.
func snapshot(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "%s %d %s %d\n", path, info.Size(), info.Mode(), info.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}
