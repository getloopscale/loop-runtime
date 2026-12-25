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
