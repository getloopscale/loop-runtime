// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package chartcopy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeChart(t *testing.T, dir, chartYAML string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte(chartYAML), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFileDependenciesAreTheSiblingCharts(t *testing.T) {
	root := t.TempDir()
	chart := filepath.Join(root, "app")
	writeChart(t, chart, "apiVersion: v2\nname: app\ndependencies:\n  - name: common\n    version: \">=0.1.0\"\n    repository: \"file://../common\"\n")
	deps, err := fileDependencies(chart)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 1 || deps[0] != filepath.Join(root, "common") {
		t.Fatalf("fileDependencies = %v, want [%s]", deps, filepath.Join(root, "common"))
	}
	for _, tc := range []struct{ name, repository, want string }{
		{"a remote repository", "https://charts.example.invalid", "only file:// dependencies"},
		{"a chart that is not a sibling", "file://../../elsewhere/common", "not a sibling chart"},
	} {
		writeChart(t, chart, "apiVersion: v2\nname: app\ndependencies:\n  - name: common\n    repository: "+tc.repository+"\n")
		if _, err := fileDependencies(chart); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: fileDependencies = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

// The key follows the sources of the chart and of its dependencies, and ignores what helm
// dependency build writes, so a chart built in place by an older checkout shares the key.
func TestContentKeyFollowsTheSources(t *testing.T) {
	root := t.TempDir()
	chart := filepath.Join(root, "app")
	writeChart(t, chart, "apiVersion: v2\nname: app\n")
	key := func() string {
		k, err := contentKey([]string{chart})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	first := key()
	for _, generated := range []string{filepath.Join("charts", "common-0.1.0.tgz"), filepath.Join("tmpcharts-1", "x")} {
		if err := os.MkdirAll(filepath.Join(chart, filepath.Dir(generated)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chart, generated), []byte("built"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if key() != first {
		t.Error("the key changed with what helm dependency build writes")
	}
	if err := os.WriteFile(filepath.Join(chart, "templates", "a.yaml"), []byte("kind: X\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key() == first {
		t.Error("the key did not change with a new template")
	}
}

// A chart of this repository may link a directory from elsewhere in the tree, as
// loop-runtime-monitoring links its dashboards and rules, and helm reads through the link. The
// copy holds the linked files themselves, and the key follows them.
// helm dependency build, run on the chart by another process, removes its tmpcharts directory
// at any time. A link to nowhere under that name stands for one gone between the listing of the
// chart and the look at it: the sources are read without it.
func TestContentKeyIgnoresADependencyBuildGoneMidListing(t *testing.T) {
	chart := filepath.Join(t.TempDir(), "app")
	writeChart(t, chart, "apiVersion: v2\nname: app\n")
	want, err := contentKey([]string{chart})
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"tmpcharts-2", "charts"} {
		if err := os.Symlink(filepath.Join(chart, "removed-"+gone), filepath.Join(chart, gone)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := contentKey([]string{chart})
	if err != nil {
		t.Fatalf("contentKey with a dependency build gone mid listing: %v", err)
	}
	if got != want {
		t.Error("the key changed with what helm dependency build writes")
	}
}

func TestResolveFollowsALinkedDirectory(t *testing.T) {
	t.Setenv(CacheEnv, t.TempDir())
	root := t.TempDir()
	shared := filepath.Join(root, "shared", "dashboards")
	if err := os.MkdirAll(shared, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "api.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "charts", "app")
	writeChart(t, chart, "apiVersion: v2\nname: app\nversion: 0.1.0\n")
	if err := os.Symlink(filepath.Join("..", "..", "shared", "dashboards"), filepath.Join(chart, "dashboards")); err != nil {
		t.Fatal(err)
	}
	first, err := contentKey([]string{chart})
	if err != nil {
		t.Fatalf("contentKey of a chart with a linked directory: %v", err)
	}
	copied, err := Copy(t.TempDir(), chart)
	if err != nil {
		t.Fatalf("Copy of a chart with a linked directory: %v", err)
	}
	info, err := os.Lstat(filepath.Join(copied, "dashboards", "api.json"))
	if err != nil {
		t.Fatalf("the copy lacks the linked file: %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("the copy of the linked file has mode %v, want a regular file", info.Mode())
	}
	if err := os.WriteFile(filepath.Join(shared, "api.json"), []byte(`{"title":"API"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if second, err := contentKey([]string{chart}); err != nil || second == first {
		t.Errorf("contentKey after the linked file changed = %q, %v; want a key other than %q", second, err, first)
	}
}

// helmfile changes into infra/helmfile and renders ../../charts/<chart> there with --skip-deps.
// In the view, that path is the chart with its dependencies built, the other entries are the
// repository's own, and the repository's chart is left as it was.
func TestRepositoryLinksTheBuiltCharts(t *testing.T) {
	t.Setenv(CacheEnv, t.TempDir())
	root := t.TempDir()
	writeChart(t, filepath.Join(root, "charts", "common"), "apiVersion: v2\nname: common\nversion: 0.1.0\ntype: library\n")
	writeChart(t, filepath.Join(root, "charts", "app"), "apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n  - name: common\n    version: 0.1.0\n    repository: \"file://../common\"\n")
	if err := os.WriteFile(filepath.Join(root, "charts", "README"), []byte("charts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "infra", "helmfile"), 0o750); err != nil {
		t.Fatal(err)
	}
	view := t.TempDir()
	if err := Repository(root, view, filepath.Join("infra", "helmfile")); err != nil {
		t.Fatalf("Repository: %v", err)
	}
	// helmfile changes into infra/helmfile, and the kernel resolves ../.. from there.
	t.Chdir(filepath.Join(view, "infra", "helmfile"))
	if _, err := os.Stat(filepath.Join("..", "..", "charts", "app", "charts", "common-0.1.0.tgz")); err != nil {
		t.Errorf("the chart helmfile finds from infra/helmfile has no built dependency: %v", err)
	}
	if _, err := os.Stat(filepath.Join(view, "charts", "README")); err != nil {
		t.Errorf("the view lacks a file of charts/ that is not a chart: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "charts", "app", "charts")); err == nil {
		t.Error("Repository built the dependencies in the repository's chart")
	}
}

// An entry whose chart lost its Chart.yaml (a cleanup of the temporary directory that removed
// files and kept directories) is built again in place; it used to make every later Resolve
// fail on the rename, since the entry was not empty (#1975).
func TestResolveRebuildsAnEntryWithoutItsChartYAML(t *testing.T) {
	t.Setenv(CacheEnv, t.TempDir())
	chart := filepath.Join(t.TempDir(), "charts", "app")
	writeChart(t, chart, "apiVersion: v2\nname: app\nversion: 0.1.0\n")
	built, err := Resolve(chart)
	if err != nil {
		t.Fatalf("first Resolve: %v", err)
	}
	if err := os.Remove(filepath.Join(built, "Chart.yaml")); err != nil {
		t.Fatal(err)
	}
	again, err := Resolve(chart)
	if err != nil {
		t.Fatalf("Resolve over an entry without Chart.yaml: %v", err)
	}
	if again != built {
		t.Errorf("Resolve gave %s, want the entry %s", again, built)
	}
	if _, err := os.Stat(filepath.Join(again, "Chart.yaml")); err != nil {
		t.Errorf("the rebuilt entry has no Chart.yaml: %v", err)
	}
}
