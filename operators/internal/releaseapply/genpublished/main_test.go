// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// history is a clone with two releases: v0.1.0 before the status schema table existed, and
// v0.2.0 with schema 1 written. The test runs in its releaseapply directory, as go generate does.
func history(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	pkg := filepath.Join(root, "operators", "internal", "releaseapply")
	types := filepath.Join(root, "operators", "api", "v1", "delivery_types.go")
	for _, dir := range []string{pkg, filepath.Dir(types)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write(types, "package v1\n")
	git("add", ".")
	git("commit", "-q", "-m", "first")
	git("tag", "v0.1.0")
	write(filepath.Join(pkg, tablePath), `{"1":["intent","phase"]}`)
	write(types, "package v1\n\nconst EnvironmentReleaseStatusWritableSchemaVersion int64 = 1\n")
	git("add", ".")
	git("commit", "-q", "-m", "second")
	git("tag", "v0.2.0")
	git("tag", "v0.3.0-rc.1")
	t.Chdir(pkg)
}

func TestFromGitReadsEveryReleaseTag(t *testing.T) {
	history(t)
	releases, err := FromGit()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := Encode(releases)
	want, _ := Encode([]Release{
		{Tag: "v0.1.0", Writable: 1},
		{Tag: "v0.2.0", Writable: 1, Table: map[string][]string{"1": {"intent", "phase"}}},
	})
	if string(got) != string(want) {
		t.Fatalf("FromGit() = %s, want %s (a prerelease tag is not a release)", got, want)
	}
}

func TestFromGitRefusesAClonelessTree(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Chdir(dir)
	if _, err := FromGit(); err == nil || !strings.Contains(err.Error(), "git fetch --tags") {
		t.Fatalf("FromGit() outside a clone = %v, want an error that says to fetch the tags", err)
	}
}

func TestCheckHoldsTheFileToTheTags(t *testing.T) {
	history(t)
	releases, err := FromGit()
	if err != nil {
		t.Fatal(err)
	}
	current, err := Current("v0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	good, _ := Encode(releases)
	withNext, _ := Encode(append(releases, current))
	lied, _ := Encode([]Release{releases[0], {Tag: "v0.2.0", Writable: 1, Table: map[string][]string{"1": {"intent", "phase", "late"}}}})
	short, _ := Encode(releases[:1])
	notCurrent, _ := Encode(append(releases, Release{Tag: "v0.3.0", Writable: 2, Table: current.Table}))
	for _, tc := range []struct {
		name, file, want string
	}{
		{"the file the tags hold", string(good), ""},
		{"the next release recorded as the current tree", string(withNext), ""},
		{"a published table changed", string(lied), "is not what the release tags hold"},
		{"a tag missing from the file", string(short), "records 1 releases and the clone has 2 tags"},
		{"an untagged release that is not the current tree", string(notCurrent), "not tagged yet and is not the current tree"},
		{"a field the file does not know", strings.Replace(string(good), `"writable"`, `"writes"`, 1), "unknown field"},
		{"another layout", strings.ReplaceAll(string(good), "\n", ""), "not in the form genpublished writes"},
	} {
		err := Check([]byte(tc.file), releases)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: Check() = %v, want nil", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: Check() = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}
