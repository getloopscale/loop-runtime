// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A pull request writes its changelog entry in a fragment, changelog.d/<slug>.<type>.md, and
// leaves CHANGELOG.md alone: every pull request that added its line under `## [Unreleased]`
// conflicted with every other one in GitHub's merge queue, whose merge uses no merge driver.
// .github/scripts/changelog_fragments.py checks a pull request (`check`) and folds the
// fragments into the changelog at release time (`release`). These tests run it over scratch
// repositories with changelogs and fragments written here, never over this repository's
// CHANGELOG.md.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const changelogBase = `# Changelog

Intro text.

## [Unreleased]

### Added

- An existing addition. (#1)

### Fixed

- An existing fix. (#2)

## [0.1.0] - 2026-01-01

### Added

- The first release. (#0)
`

type changelogRepo struct {
	t   *testing.T
	dir string
}

func newChangelogRepo(t *testing.T, changelog string) *changelogRepo {
	t.Helper()
	r := &changelogRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "develop")
	r.commit(map[string]string{"CHANGELOG.md": changelog, "README": "start"})
	return r
}

func (r *changelogRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *changelogRepo) write(files map[string]string) {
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

// commit writes the files, commits every change in the tree and returns the new commit.
func (r *changelogRepo) commit(files map[string]string) string {
	r.t.Helper()
	r.write(files)
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "change")
	return r.git("rev-parse", "HEAD")
}

func (r *changelogRepo) read(name string) string {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(data)
}

func (r *changelogRepo) script(args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("python3", append([]string{"-I", filepath.Join(repoRoot(), ".github", "scripts", "changelog_fragments.py")}, args...)...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestChangelogCheckAcceptsAPullRequestThatAddsAFragment(t *testing.T) {
	for _, content := range []string{
		"The scale request keeps one replica when `min` is left out. (#1240)\n",
		"An entry without a final newline. (#7)",
		"An entry for two issues. (#1388, #1487)\n",
	} {
		r := newChangelogRepo(t, changelogBase)
		base := r.git("rev-parse", "HEAD")
		r.commit(map[string]string{"changelog.d/scale-min-default.fixed.md": content, "main.go": "package main\n"})
		if out, err := r.script("check", base); err != nil {
			t.Errorf("check refused the fragment %q: %v\n%s", content, err, out)
		}
	}
}

func TestChangelogCheckRefusesAPullRequestThatAddsAnEntryToUnreleased(t *testing.T) {
	r := newChangelogRepo(t, changelogBase)
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"CHANGELOG.md": strings.Replace(changelogBase, "- An existing fix. (#2)\n", "- An existing fix. (#2)\n- A new fix. (#3)\n", 1)})
	out, err := r.script("check", base)
	if err == nil {
		t.Fatalf("check accepted a pull request that edits [Unreleased]:\n%s", out)
	}
	if !strings.Contains(out, "changelog.d/") {
		t.Errorf("the refusal does not say where the entry goes:\n%s", out)
	}
}

func TestChangelogCheckAcceptsAnEditOfAReleasedSection(t *testing.T) {
	r := newChangelogRepo(t, changelogBase)
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"CHANGELOG.md": strings.Replace(changelogBase, "The first release.", "The first release, corrected.", 1)})
	if out, err := r.script("check", base); err != nil {
		t.Errorf("check refused an edit outside [Unreleased]: %v\n%s", err, out)
	}
}

func TestChangelogCheckRefusesAMalformedFragment(t *testing.T) {
	cases := map[string]string{
		"changelog.d/scale-min.feature.md":      "An unknown type. (#1)\n",
		"changelog.d/Scale-Min.fixed.md":        "An uppercase slug. (#1)\n",
		"changelog.d/scale_min.fixed.md":        "An underscore in the slug. (#1)\n",
		"changelog.d/.fixed.md":                 "No slug. (#1)\n",
		"changelog.d/scale-min.fixed.txt":       "Not markdown. (#1)\n",
		"changelog.d/scale-min.fixed":           "No extension. (#1)\n",
		"changelog.d/api/scale-min.fixed.md":    "In a subdirectory. (#1)\n",
		"changelog.d/two-lines.fixed.md":        "First line. (#1)\nSecond line. (#1)\n",
		"changelog.d/no-reference.fixed.md":     "No reference at the end.\n",
		"changelog.d/reference-inside.fixed.md": "A reference (#1) that does not end the line.\n",
		"changelog.d/period-after.fixed.md":     "A period after the reference (#1).\n",
		"changelog.d/bullet.fixed.md":           "- A bullet the release adds itself. (#1)\n",
		"changelog.d/empty.fixed.md":            "",
		"changelog.d/blank-line.fixed.md":       "\nAn entry after a blank line. (#1)\n",
		"changelog.d/trailing-space.fixed.md":   "A trailing space. (#1) \n",
		"changelog.d/carriage-return.fixed.md":  "A Windows line end. (#1)\r\n",
	}
	for name, content := range cases {
		r := newChangelogRepo(t, changelogBase)
		base := r.git("rev-parse", "HEAD")
		r.commit(map[string]string{name: content})
		out, err := r.script("check", base)
		if err == nil {
			t.Errorf("check accepted %s with %q:\n%s", name, content, out)
			continue
		}
		if !strings.Contains(out, name) {
			t.Errorf("the refusal of %s does not name the file:\n%s", name, out)
		}
	}
}

func TestChangelogCheckRefusesAModifiedFragmentThatBreaksTheFormat(t *testing.T) {
	r := newChangelogRepo(t, changelogBase)
	r.commit(map[string]string{"changelog.d/scale-min.fixed.md": "A fix. (#1)\n"})
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"changelog.d/scale-min.fixed.md": "A fix without its reference.\n"})
	if out, err := r.script("check", base); err == nil {
		t.Errorf("check accepted a fragment edited out of format:\n%s", out)
	}
}

const changelogFolded = `# Changelog

Intro text.

## [Unreleased]

### Added

- An existing addition. (#1)
- A second addition, from a duplicated heading. (#4)
- Alpha addition. (#10)
- Beta addition. (#11)

### Deprecated

- A deprecation. (#12)

### Fixed

- An existing fix. (#2)
- A fix. (#13)

### Security

- A security fix. (#14)

## [0.1.0] - 2026-01-01

### Added

- The first release. (#0)
`

var changelogFragments = map[string]string{
	"changelog.d/beta.added.md":         "Beta addition. (#11)\n",
	"changelog.d/alpha.added.md":        "Alpha addition. (#10)\n",
	"changelog.d/old-api.deprecated.md": "A deprecation. (#12)\n",
	"changelog.d/a-fix.fixed.md":        "A fix. (#13)",
	"changelog.d/cve.security.md":       "A security fix. (#14)\n",
}

// The base has a second `### Added` heading, as concurrent merges left one in 0.6.0.
var changelogWithDuplicateHeading = strings.Replace(changelogBase, "## [0.1.0]",
	"### Added\n\n- A second addition, from a duplicated heading. (#4)\n\n## [0.1.0]", 1)

func TestChangelogReleaseFoldsTheFragmentsIntoUnreleased(t *testing.T) {
	r := newChangelogRepo(t, changelogWithDuplicateHeading)
	r.commit(changelogFragments)
	if out, err := r.script("release"); err != nil {
		t.Fatalf("release: %v\n%s", err, out)
	}
	if got := r.read("CHANGELOG.md"); got != changelogFolded {
		t.Errorf("CHANGELOG.md after the release:\n%s\nwant:\n%s", got, changelogFolded)
	}
	for name := range changelogFragments {
		if _, err := os.Stat(filepath.Join(r.dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s is still there after the release (stat: %v)", name, err)
		}
	}
}

func TestChangelogReleaseWithAVersionMovesUnreleasedUnderIt(t *testing.T) {
	r := newChangelogRepo(t, changelogWithDuplicateHeading)
	r.commit(changelogFragments)
	if out, err := r.script("release", "--version", "0.2.0", "--date", "2026-12-30"); err != nil {
		t.Fatalf("release: %v\n%s", err, out)
	}
	want := strings.Replace(changelogFolded, "## [Unreleased]\n", "## [Unreleased]\n\n## [0.2.0] - 2026-12-30\n", 1)
	if got := r.read("CHANGELOG.md"); got != want {
		t.Errorf("CHANGELOG.md after the release:\n%s\nwant:\n%s", got, want)
	}
}

func TestChangelogReleaseRefusesAndChangesNothing(t *testing.T) {
	cases := []struct {
		name      string
		changelog string
		files     map[string]string
		args      []string
	}{
		{"a malformed fragment", changelogBase, map[string]string{"changelog.d/bad.fixed.md": "No reference.\n"}, nil},
		{"a file that is not a fragment", changelogBase, map[string]string{"changelog.d/notes.txt": "notes\n"}, nil},
		{"an unknown heading in Unreleased", strings.Replace(changelogBase, "### Fixed", "### Improved", 1), map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, nil},
		{"text outside an entry in Unreleased", strings.Replace(changelogBase, "## [Unreleased]\n", "## [Unreleased]\n\nLoose text.\n", 1), map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, nil},
		{"a version already released", changelogBase, map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, []string{"--version", "0.1.0", "--date", "2026-12-30"}},
		{"a version that is not semver", changelogBase, map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, []string{"--version", "v0.2", "--date", "2026-12-30"}},
		{"a malformed date", changelogBase, map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, []string{"--version", "0.2.0", "--date", "30/12/2026"}},
		{"a version without a date", changelogBase, map[string]string{"changelog.d/ok.fixed.md": "Fine. (#1)\n"}, []string{"--version", "0.2.0"}},
		{"nothing to release", "# Changelog\n\n## [Unreleased]\n\n## [0.1.0] - 2026-01-01\n\n### Added\n\n- The first release. (#0)\n", nil, []string{"--version", "0.2.0", "--date", "2026-12-30"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newChangelogRepo(t, c.changelog)
			r.commit(c.files)
			out, err := r.script(append([]string{"release"}, c.args...)...)
			if err == nil {
				t.Fatalf("release succeeded:\n%s", out)
			}
			if status := r.git("status", "--porcelain"); status != "" {
				t.Errorf("release changed the tree although it failed:\n%s", status)
			}
		})
	}
}

func TestChangelogCheckAcceptsTheChangeTheReleaseMakes(t *testing.T) {
	for _, args := range [][]string{nil, {"--version", "0.2.0", "--date", "2026-12-30"}} {
		r := newChangelogRepo(t, changelogWithDuplicateHeading)
		base := r.commit(changelogFragments)
		if out, err := r.script(append([]string{"release"}, args...)...); err != nil {
			t.Fatalf("release %v: %v\n%s", args, err, out)
		}
		r.commit(map[string]string{"published.json": "{}\n"})
		if out, err := r.script("check", base); err != nil {
			t.Errorf("check refused the release %v: %v\n%s", args, err, out)
		}
	}
}

func TestChangelogCheckRefusesAReleaseWithAnEntryAddedByHand(t *testing.T) {
	r := newChangelogRepo(t, changelogBase)
	base := r.commit(changelogFragments)
	if out, err := r.script("release", "--version", "0.2.0", "--date", "2026-12-30"); err != nil {
		t.Fatalf("release: %v\n%s", err, out)
	}
	released := r.read("CHANGELOG.md")
	r.commit(map[string]string{"CHANGELOG.md": strings.Replace(released, "- A fix. (#13)\n", "- A fix. (#13)\n- Written by hand. (#99)\n", 1)})
	if out, err := r.script("check", base); err == nil {
		t.Errorf("check accepted a release with an entry no fragment carried:\n%s", out)
	}
}

func TestChangelogCheckRefusesABaseThatIsNotACommit(t *testing.T) {
	r := newChangelogRepo(t, changelogBase)
	if out, err := r.script("check", "0000000000000000000000000000000000000000"); err == nil {
		t.Errorf("check accepted a base that does not exist:\n%s", out)
	}
}
