// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package repoinvariants

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// TestQualityGatesBuildTheChartDependenciesOfAFreshClone runs `task quality:gates`' chart step
// on a copy of the repository's Taskfiles and charts without their built dependencies, as a
// fresh clone has them: `charts/*/charts/` is gitignored. Before that step, crd-semantic-diff
// failed on every fresh clone, because `helm template charts/loop-runtime-crds` refuses a
// chart whose file:// dependency on loop-runtime-common was never built (#1923).
func TestQualityGatesBuildTheChartDependenciesOfAFreshClone(t *testing.T) {
	for _, tool := range []string{"task", "helm"} {
		if _, err := exec.LookPath(tool); err != nil {
			// A failure, not a skip: both are declared prerequisites of quality:gates.
			t.Fatalf("%s is not on PATH, and it is a declared prerequisite of quality:gates", tool)
		}
	}
	root := qtestutil.MustRepoRoot()
	fresh := t.TempDir()
	copyFile(t, filepath.Join(root, "Taskfile.yml"), filepath.Join(fresh, "Taskfile.yml"))
	copyTree(t, filepath.Join(root, "taskfiles"), filepath.Join(fresh, "taskfiles"))
	copyTree(t, filepath.Join(root, "charts"), filepath.Join(fresh, "charts"))

	charts := chartsWithDependencies(t, filepath.Join(fresh, "charts"))
	if len(charts) == 0 {
		t.Fatal("no chart under charts/ declares a dependency: the test would prove nothing")
	}

	dry := exec.Command("task", "--dry", "quality:gates")
	dry.Dir = fresh
	out, err := dry.CombinedOutput()
	if err != nil {
		t.Fatalf("task --dry quality:gates: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "helm dependency build") {
		t.Fatalf("quality:gates runs no `helm dependency build`, so its gates render charts "+
			"without their dependencies on a fresh clone:\n%s", out)
	}

	deps := exec.Command("task", "quality:chart-deps")
	deps.Dir = fresh
	if out, err := deps.CombinedOutput(); err != nil {
		t.Fatalf("task quality:chart-deps on a fresh tree: %v\n%s", err, out)
	}
	for _, chart := range charts {
		render := exec.Command("helm", "template", chart)
		if out, err := render.CombinedOutput(); err != nil {
			t.Errorf("helm template %s after quality:chart-deps: %v\n%s", chart, err, out)
		}
	}
}

// chartsWithDependencies lists the charts directly under dir whose Chart.yaml declares any.
func chartsWithDependencies(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var charts []string
	for _, e := range entries {
		chart, err := os.ReadFile(filepath.Join(dir, e.Name(), "Chart.yaml"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(chart), "\n") {
			if strings.HasPrefix(line, "dependencies:") {
				charts = append(charts, filepath.Join(dir, e.Name()))
				break
			}
		}
	}
	return charts
}

// copyTree copies src to dst, leaving out what a fresh clone does not have: the built
// dependencies of a chart (its charts/ directory).
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "charts" && path != src {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		copyFile(t, path, filepath.Join(dst, rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
