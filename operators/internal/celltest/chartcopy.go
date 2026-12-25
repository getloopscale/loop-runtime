// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celltest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// chartCacheEnv names the directory where the charts with their dependencies resolved are
// kept, shared by every test process of the machine. Unset, it is under os.TempDir().
const chartCacheEnv = "CELLTEST_CHART_CACHE"

// ChartWorkingCopy is a copy of chart, in a directory of the test alone, with its file://
// dependencies built and, under a mutant (mutationtest.FilesEnv), its mutated files in
// place. helm dependency build writes into the chart it builds, so it never runs on the chart
// of the repository: test processes run in parallel (one per mutant, one per package), and
// one building a chart while another renders it fails the second (#1503).
func ChartWorkingCopy(t testing.TB, chart string) string {
	t.Helper()
	chart, err := filepath.Abs(chart)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := resolvedChart(chart)
	if err != nil {
		t.Fatalf("resolve the dependencies of chart %s: %v", chart, err)
	}
	// os.MkdirTemp, not t.TempDir: a TestMain renders charts through a testing.TB of its own
	// (the shared API server of deliveryagent), which only provides Cleanup.
	tmp, err := os.MkdirTemp("", "celltest-chart-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	dir := filepath.Join(tmp, filepath.Base(chart))
	if err := os.CopyFS(dir, os.DirFS(resolved)); err != nil {
		t.Fatalf("copy chart %s: %v", chart, err)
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

// resolvedChart is chart with its dependencies built, in the machine's chart cache, under a
// key of the content of the chart and of its file:// dependencies. The first process to need a
// key builds it in a directory of its own and renames it in place, under an exclusive lock on
// the key, so the others wait for it and then read only.
func resolvedChart(chart string) (string, error) {
	deps, err := fileDependencies(chart)
	if err != nil {
		return "", err
	}
	key, err := contentKey(append([]string{chart}, deps...))
	if err != nil {
		return "", err
	}
	root := os.Getenv(chartCacheEnv)
	if root == "" {
		root = filepath.Join(os.TempDir(), "loop-runtime-celltest-charts")
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return "", err
	}
	entry := filepath.Join(root, key)
	built := filepath.Join(entry, filepath.Base(chart))

	lock, err := os.OpenFile(entry+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: a lock file in the chart cache
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("lock %s: %w", lock.Name(), err)
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()

	if _, err := os.Stat(filepath.Join(built, "Chart.yaml")); err == nil {
		return built, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	staging, err := os.MkdirTemp(root, key+".building-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	for _, dir := range append([]string{chart}, deps...) {
		if err := copySources(filepath.Join(staging, filepath.Base(dir)), dir); err != nil {
			return "", err
		}
	}
	if err := buildDependencies(filepath.Join(staging, filepath.Base(chart))); err != nil {
		return "", err
	}
	if err := os.Rename(staging, entry); err != nil {
		return "", err
	}
	return built, nil
}

// buildDependencies runs helm dependency build in dir.
func buildDependencies(dir string) error {
	out, err := exec.Command("helm", "dependency", "build", dir).CombinedOutput() //nolint:gosec // G204: helm on PATH, run by a test on a copy of a chart of this repository
	if err != nil {
		return fmt.Errorf("helm dependency build %s: %w: %s", dir, err, out)
	}
	return nil
}

// fileDependencies are the directories of the file:// dependencies of chart. Each must be a
// sibling of chart, as the charts of this repository are, so a copy of both keeps the path.
func fileDependencies(chart string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(chart, "Chart.yaml")) //nolint:gosec // G304: a chart of this repository
	if err != nil {
		return nil, err
	}
	var meta struct {
		Dependencies []struct {
			Name       string `json:"name"`
			Repository string `json:"repository"`
		} `json:"dependencies"`
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("%s/Chart.yaml: %w", chart, err)
	}
	var deps []string
	for _, d := range meta.Dependencies {
		path, ok := strings.CutPrefix(d.Repository, "file://")
		if !ok {
			return nil, fmt.Errorf("%s depends on %s from %q: a test renders only charts whose dependencies are in this repository", chart, d.Name, d.Repository)
		}
		dir := filepath.Clean(filepath.Join(chart, path))
		if filepath.Dir(dir) != filepath.Dir(chart) {
			return nil, fmt.Errorf("%s depends on %s at %s, which is not a sibling chart", chart, d.Name, dir)
		}
		deps = append(deps, dir)
	}
	return deps, nil
}

// skipped is what a chart directory holds that is not a source of the chart: what helm
// dependency build writes.
func skipped(rel string, d fs.DirEntry) bool {
	return d.IsDir() && (rel == "charts" || strings.HasPrefix(rel, "tmpcharts"))
}

// copySources copies the sources of the chart at src to dst.
func copySources(dst, src string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if skipped(rel, d) {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		raw, err := os.ReadFile(path) //nolint:gosec // G304: a file of a chart of this repository
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o600)
	})
}

// contentKey is a digest of the sources of the charts in dirs: their relative paths and bytes.
func contentKey(dirs []string) (string, error) {
	h := sha256.New()
	for _, dir := range dirs {
		var files []string
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			if skipped(rel, d) {
				return filepath.SkipDir
			}
			if !d.IsDir() {
				files = append(files, rel)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		slices.Sort(files)
		for _, rel := range files {
			raw, err := os.ReadFile(filepath.Join(dir, rel)) //nolint:gosec // G304: a file of a chart of this repository
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "%s\x00%s\x00%d\x00", filepath.Base(dir), rel, len(raw))
			h.Write(raw)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}
