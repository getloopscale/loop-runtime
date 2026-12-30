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

// Repository lays out in dir a view of the repository at root for a tool that renders its
// charts in place, as helmfile does: the entries of root are linked, except charts/, whose
// charts are linked to their copies with dependencies built (Resolve). workDirs are the
// directories, relative to root, the tool changes into: each is a real directory of the view,
// as is every directory above it, because the kernel resolves .. from the target of a link. A
// path the tool joins from infra/helmfile, such as ../../charts/loop-runtime-api, then lands on
// the built copy, and the repository is never written. dir must be empty; the caller owns it.
func Repository(root, dir string, workDirs ...string) error {
	realDirs := map[string]bool{}
	for _, work := range workDirs {
		for rel := filepath.Clean(work); rel != "." && rel != string(filepath.Separator); rel = filepath.Dir(rel) {
			realDirs[rel] = true
		}
	}
	if err := layOut(root, dir, ".", realDirs); err != nil {
		return err
	}
	return layOutCharts(filepath.Join(root, "charts"), filepath.Join(dir, "charts"))
}

// layOut links in dir/rel each entry of root/rel, except charts/ at the top, which
// layOutCharts lays out, and the directories in realDirs, which it makes and lays out in turn.
func layOut(root, dir, rel string, realDirs map[string]bool) error {
	entries, err := os.ReadDir(filepath.Join(root, rel))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		child := filepath.Join(rel, entry.Name())
		switch {
		case child == "charts":
		case realDirs[child]:
			if err := os.Mkdir(filepath.Join(dir, child), 0o750); err != nil {
				return err
			}
			if err := layOut(root, dir, child, realDirs); err != nil {
				return err
			}
		default:
			if err := os.Symlink(filepath.Join(root, child), filepath.Join(dir, child)); err != nil {
				return err
			}
		}
	}
	return nil
}

// layOutCharts links in dir each chart of the directory charts to its copy with dependencies
// built, and any other entry to itself.
func layOutCharts(charts, dir string) error {
	entries, err := os.ReadDir(charts)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	for _, entry := range entries {
		src := filepath.Join(charts, entry.Name())
		chart, err := isChart(src)
		if err != nil {
			return err
		}
		if chart {
			if src, err = Resolve(src); err != nil {
				return fmt.Errorf("resolve the dependencies of chart %s: %w", filepath.Join(charts, entry.Name()), err)
			}
		}
		if err := os.Symlink(src, filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// isChart tells whether path is a chart directory: a directory with a Chart.yaml.
func isChart(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(path, "Chart.yaml")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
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
	// An entry without the chart's Chart.yaml is a partial one (a cleanup of the temporary
	// directory removes files and keeps directories): the lock keeps every reader out of it,
	// so it goes before the rename, which fails onto a directory that is not empty (#1975).
	if err := os.RemoveAll(entry); err != nil { //nolint:gosec // G703: an entry of the chart cache, named by a content key
		return "", fmt.Errorf("remove the partial chart cache entry %s: %w", entry, err)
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
// dependency build writes. rel is relative to the chart.
func skipped(rel string) bool {
	return rel == "charts" || strings.HasPrefix(rel, "tmpcharts")
}

// copySources copies the sources of the chart at src to dst, each linked file as the file itself.
func copySources(dst, src string) error {
	files, err := sourceFiles(src)
	if err != nil {
		return err
	}
	for _, rel := range files {
		raw, err := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // G304: a file of a chart of this repository
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// sourceFiles are the paths, relative to dir and sorted, of the sources of the chart at dir. A
// link is followed, as helm follows it when it loads the chart: loop-runtime-monitoring links
// its dashboards and rules from infra/helm/monitoring. A link back into a directory already
// being walked is refused rather than walked forever.
func sourceFiles(dir string) ([]string, error) {
	var files []string
	var walk func(rel string, open []string) error
	walk = func(rel string, open []string) error {
		target, err := filepath.EvalSymlinks(filepath.Join(dir, rel))
		if err != nil {
			return err
		}
		if slices.Contains(open, target) {
			return fmt.Errorf("chart %s: %s links back to %s", dir, rel, target)
		}
		open = append(open, target)
		entries, err := os.ReadDir(filepath.Join(dir, rel))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			child := filepath.Join(rel, entry.Name())
			// Skipped by its name before it is looked at: helm dependency build, run on the chart
			// by another process, removes its tmpcharts directory at any time, so it may be gone
			// between the listing and the stat.
			if skipped(child) {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, child))
			if err != nil {
				return err
			}
			switch {
			case info.IsDir():
				if err := walk(child, open); err != nil {
					return err
				}
			case info.Mode().IsRegular():
				files = append(files, child)
			default:
				return fmt.Errorf("chart %s: %s is neither a file nor a directory", dir, child)
			}
		}
		return nil
	}
	if err := walk(".", nil); err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

// contentKey is a digest of the sources of the charts in dirs: their relative paths and bytes.
func contentKey(dirs []string) (string, error) {
	h := sha256.New()
	for _, dir := range dirs {
		files, err := sourceFiles(dir)
		if err != nil {
			return "", err
		}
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
