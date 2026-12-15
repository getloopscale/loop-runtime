// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildOfCommit_FindsTheBuildOfTheCommit(t *testing.T) {
	builds := []BuildSummary{{BuildID: "b2", CommitSHA: "bbb"}, {BuildID: "b1", CommitSHA: "aaa"}}

	got, ok := BuildOfCommit(builds, "aaa")

	if !ok || got.BuildID != "b1" {
		t.Errorf("BuildOfCommit(aaa) = %+v, %v; want b1", got, ok)
	}
	if _, ok := BuildOfCommit(builds, "ccc"); ok {
		t.Error("BuildOfCommit found a build for a commit the list does not have")
	}
}

func TestNewestBuildThatBuiltItsImage_SkipsFailedBuildsAndReusedImages(t *testing.T) {
	builds := []BuildSummary{
		{BuildID: "reused", Status: "SUCCEEDED", Apps: []BuildApp{{Name: "web", ImageReused: true}}},
		{BuildID: "failed", Status: "FAILED", Apps: []BuildApp{{Name: "web"}}},
		{BuildID: "built", Status: "SUCCEEDED", Apps: []BuildApp{{Name: "web"}}},
		{BuildID: "older", Status: "SUCCEEDED", Apps: []BuildApp{{Name: "web"}}},
	}

	got, ok := NewestBuildThatBuiltItsImage(builds)

	if !ok || got.BuildID != "built" {
		t.Errorf("NewestBuildThatBuiltItsImage = %+v, %v; want built", got, ok)
	}
}

func TestNewestBuildThatBuiltItsImage_NeedsABuildWithApps(t *testing.T) {
	builds := []BuildSummary{
		{BuildID: "reused", Status: "SUCCEEDED", Apps: []BuildApp{{Name: "web", ImageReused: true}}},
		{BuildID: "no-apps", Status: "SUCCEEDED"},
	}

	if got, ok := NewestBuildThatBuiltItsImage(builds); ok {
		t.Errorf("found %+v; a build that reused its image or lists no app built nothing", got)
	}
}

func TestEventNames_ReadsTheEventLinesUpToMax(t *testing.T) {
	stream := "id: 1\nevent: build.started\ndata: {}\n\n: heartbeat\n\nevent: build.succeeded\ndata: {}\n\nevent: deploy.completed\ndata: {}\n\n"

	if got := EventNames(strings.NewReader(stream), 10); strings.Join(got, ",") != "build.started,build.succeeded,deploy.completed" {
		t.Errorf("EventNames = %v", got)
	}
	if got := EventNames(strings.NewReader(stream), 1); len(got) != 1 {
		t.Errorf("EventNames with max 1 = %v", got)
	}
}

func TestLoadFixture_RefusesAnIncompleteEnvironment(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(FixtureRemoteEnv, "ssh://git@git.example:443")
	t.Setenv(IdentityEmailEnv, "validate@example.com")
	cases := map[string][3]string{
		"no repository":      {"", key, "1"},
		"a repository name":  {"staging-fixture-app", key, "1"},
		"no key file":        {"o/r", filepath.Join(t.TempDir(), "missing"), "1"},
		"no pull request":    {"o/r", key, ""},
		"a bad pull request": {"o/r", key, "zero"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(FixtureRepoEnv, c[0])
			t.Setenv(FixtureKeyFileEnv, c[1])
			t.Setenv(FixturePreviewPREnv, c[2])
			if _, err := LoadFixture(); err == nil {
				t.Error("LoadFixture accepted it")
			}
		})
	}
	t.Setenv(FixtureRepoEnv, "o/r")
	t.Setenv(FixtureKeyFileEnv, key)
	t.Setenv(FixturePreviewPREnv, "1")
	for _, name := range []string{FixtureRemoteEnv, IdentityEmailEnv} {
		t.Run("without "+name, func(t *testing.T) {
			t.Setenv(name, "")
			if _, err := LoadFixture(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("LoadFixture = %v, want an error that names %s", err, name)
			}
		})
	}
	f, err := LoadFixture()
	if err != nil || f.Repo != "o/r" || f.Remote != "ssh://git@git.example:443" || f.AuthorEmail != "validate@example.com" || f.PreviewPR != 1 || f.PreviewBranch != "preview" {
		t.Errorf("LoadFixture = %+v, %v", f, err)
	}
}
