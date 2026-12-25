// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package chartcopy gives tests a chart of this repository with its file:// dependencies built,
// without writing in the repository. helm dependency build writes into the chart it builds (a
// tmpcharts directory, then charts/), and test processes run in parallel, one per package and
// one per mutant: one building a chart in the repository while another renders it fails the
// second (#1503). Every test that builds or installs a chart goes through Copy;
// infra/tests/unit holds the repository to it (TestNoCodeBuildsOrInstallsARepositoryChartInPlace).
package chartcopy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// CacheEnv names the directory where the charts with their dependencies built are kept, shared
// by every test process of the machine. Unset, it is under os.TempDir().
const CacheEnv = "CHARTCOPY_CACHE"

// Copy copies chart, a chart directory of this repository, with its dependencies built, to
// dir/<chart's name>, and returns that path. The caller owns dir.
func Copy(dir, chart string) (string, error) {
	chart, err := filepath.Abs(chart)
	if err != nil {
		return "", err
	}
	resolved, err := Resolve(chart)
	if err != nil {
		return "", fmt.Errorf("resolve the dependencies of chart %s: %w", chart, err)
	}
	dst := filepath.Join(dir, filepath.Base(chart))
	if err := os.CopyFS(dst, os.DirFS(resolved)); err != nil {
		return "", fmt.Errorf("copy chart %s: %w", chart, err)
	}
	return dst, nil
}

// Resolve is chart, an absolute path, with its dependencies built, in the machine's chart cache, under a
// key of the content of the chart and of its file:// dependencies. The first process to need a
// key builds it in a directory of its own and renames it in place, under an exclusive lock on
// the key, so the others wait for it and then read only.
func Resolve(chart string) (string, error) {
	deps, err := fileDependencies(chart)
	if err != nil {
		return "", err
	}
	key, err := contentKey(append([]string{chart}, deps...))
	if err != nil {
		return "", err
	}
	root := os.Getenv(CacheEnv)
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
// sibling of chart, as the charts of this repository are, so a copy of both keeps the path. A
// dependency from anywhere else is refused: a test renders only charts of this repository.
func fileDependencies(chart string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(chart, "Chart.yaml")) //nolint:gosec // G304: a chart of this repository
	if err != nil {
		return nil, err
	}
	var deps []string
	for _, m := range repository.FindAllStringSubmatch(string(raw), -1) {
		path, ok := strings.CutPrefix(m[1], "file://")
		if !ok {
			return nil, fmt.Errorf("%s depends on a chart from %q: only file:// dependencies in this repository are resolved", chart, m[1])
		}
		dir := filepath.Clean(filepath.Join(chart, path))
		if filepath.Dir(dir) != filepath.Dir(chart) {
			return nil, fmt.Errorf("%s depends on the chart at %s, which is not a sibling chart", chart, dir)
		}
		deps = append(deps, dir)
	}
	return deps, nil
}

// repository is the repository line of a dependency in a Chart.yaml.
var repository = regexp.MustCompile(`(?m)^\s*repository:\s*["']?([^"'\s]+)["']?\s*$`)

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
