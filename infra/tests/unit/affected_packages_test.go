// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The pull request tier tests the packages a change can break
// (.github/scripts/affected_packages.py): what changed, what imports it in any module of the
// workspace, and the tests that read files outside their own directory. These tests run the
// script over a scratch workspace of two modules.

package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type affectedRepo struct {
	t    *testing.T
	dir  string
	base string
}

// newAffectedRepo builds a workspace of two modules:
//
//	m/x            imported by m/y and by n/a
//	m/y            imports m/x; m/z imports it from its test only
//	m/w            imports nothing of ours, imported by nothing
//	m/r            its test reads "../testdata.txt", so it is always selected
func newAffectedRepo(t *testing.T) *affectedRepo {
	t.Helper()
	r := &affectedRepo{t: t, dir: t.TempDir()}
	files := map[string]string{
		"go.work":         "go 1.22\n\nuse (\n\t./m\n\t./n\n)\n",
		"m/go.mod":        "module example.com/m\n\ngo 1.22\n",
		"m/x/x.go":        "package x\n\nfunc X() int { return 1 }\n",
		"m/x/testdata/in": "input\n",
		"m/y/y.go":        "package y\n\nimport \"example.com/m/x\"\n\nfunc Y() int { return x.X() }\n",
		"m/z/z.go":        "package z\n\nfunc Z() int { return 3 }\n",
		"m/z/z_test.go":   "package z\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/y\"\n)\n\nfunc TestZ(t *testing.T) { _ = y.Y() }\n",
		"m/w/w.go":        "package w\n\nfunc W() int { return 4 }\n",
		"m/r/r.go":        "package r\n",
		"m/r/r_test.go":   "package r\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestR(t *testing.T) { _, _ = os.ReadFile(\"../testdata.txt\") }\n",
		"n/go.mod":        "module example.com/n\n\ngo 1.22\n\nrequire example.com/m v0.0.0\n\nreplace example.com/m => ../m\n",
		"n/a/a.go":        "package a\n\nimport \"example.com/m/x\"\n\nfunc A() int { return x.X() }\n",
		"README.md":       "start\n",
		"charts/c/values": "a: 1\n",
	}
	r.write(files)
	r.git("init", "-q", "-b", "develop")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "start")
	r.base = r.git("rev-parse", "HEAD")
	return r
}

func (r *affectedRepo) write(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		path := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *affectedRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *affectedRepo) script(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("python3", append([]string{filepath.Join(repoRoot(), ".github", "scripts", "affected_packages.py")}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GOWORK="+filepath.Join(r.dir, "go.work"), "GOTOOLCHAIN=local", "GOFLAGS=", "GOPROXY=off")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("affected_packages.py %v: %v\n%s", args, err, stderr.String())
	}
	return string(out)
}

type affectedSelection struct {
	All    bool     `json:"all"`
	Reason string   `json:"reason"`
	Dirs   []string `json:"dirs"`
}

// change commits the files on top of the base and returns the script's selection.
func (r *affectedRepo) change(files map[string]string) affectedSelection {
	r.t.Helper()
	r.write(files)
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "change")
	var s affectedSelection
	if err := json.Unmarshal([]byte(r.script("compute", r.base)), &s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func TestAffectedPackagesAreTheChangedOnesAndTheirImporters(t *testing.T) {
	cases := []struct {
		name   string
		change map[string]string
		want   []string
	}{
		{"a change to x selects x, what imports it in both modules, and the readers",
			map[string]string{"m/x/x.go": "package x\n\nfunc X() int { return 2 }\n"},
			[]string{"m/r", "m/x", "m/y", "m/z", "n/a"}},
		{"a change to a package nothing imports selects it and the readers",
			map[string]string{"m/w/w.go": "package w\n\nfunc W() int { return 5 }\n"},
			[]string{"m/r", "m/w"}},
		{"a test data file selects the package that holds it",
			map[string]string{"m/x/testdata/in": "other\n"},
			[]string{"m/r", "m/x", "m/y", "m/z", "n/a"}},
		{"a Markdown file selects only the readers",
			map[string]string{"README.md": "changed\n"},
			[]string{"m/r"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := newAffectedRepo(t).change(c.change)
			if got.All || !slices.Equal(got.Dirs, c.want) {
				t.Errorf("selected all=%v %v, want %v", got.All, got.Dirs, c.want)
			}
		})
	}
}

func TestAffectedPackagesFallBackToEverything(t *testing.T) {
	cases := map[string]map[string]string{
		"a go.mod":                {"m/go.mod": "module example.com/m\n\ngo 1.22\n\n// changed\n"},
		"the go.work":             {"go.work": "go 1.22\n\nuse (\n\t./m\n\t./n\n)\n\n// changed\n"},
		"a workflow":              {".github/workflows/ci.yml": "name: CI\n"},
		"a tool pin":              {"infra/tools/tools.lock": "helm\t1\n"},
		"a file under no package": {"charts/c/values": "a: 2\n"},
		"a Go file in no package": {"m/x/testdata/gen.go": "package main\n"},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			got := newAffectedRepo(t).change(change)
			if !got.All || got.Reason == "" {
				t.Errorf("selected all=%v %v, want everything with a reason", got.All, got.Dirs)
			}
		})
	}
}

func TestAffectedPackagesSelectNamesOnlyTheSelectedPackagesOfAPattern(t *testing.T) {
	r := newAffectedRepo(t)
	r.change(map[string]string{"m/w/w.go": "package w\n\nfunc W() int { return 5 }\n"})
	selection := filepath.Join(t.TempDir(), "selection.json")
	if err := os.WriteFile(selection, []byte(r.script("compute", r.base)), 0o644); err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(r.script("select", selection, "./m/..."))
	if want := []string{"example.com/m/r", "example.com/m/w"}; !slices.Equal(got, want) {
		t.Errorf("select ./m/... = %v, want %v", got, want)
	}
	if got := strings.Fields(r.script("select", selection, "./n/...")); len(got) != 0 {
		t.Errorf("select ./n/... = %v, want none", got)
	}
	// Without a selection, as in the merge queue, a pattern names every package.
	all := strings.Fields(r.script("select", "", "./m/..."))
	if len(all) != 5 {
		t.Errorf("select with no selection = %v, want the five packages of m", all)
	}
}
