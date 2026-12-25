// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command genpublished records what each published release of the operator wrote of the
// EnvironmentRelease status: the status schema table (status_schema_fields.json) and
// EnvironmentReleaseStatusWritableSchemaVersion at each release tag, in
// published_status_schemas.json. TestStatusSchemaFollowsThePublishedReleases holds the current
// table to that file, so the test needs no git; this command is what holds the file to git.
//
// Run it in operators/internal/releaseapply, in a clone that has the release tags:
//
//	go run ./genpublished                    write the file from the tags
//	go run ./genpublished -release v0.6.0    also record the current tree as v0.6.0, in the
//	                                         release PR, before the tag exists
//	go run ./genpublished -check             fail when the file is not what the tags hold; an
//	                                         entry for a tag not yet cut must be the current tree
//
// CI runs -check on every pull request, and the release pipeline runs it on the tag.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// File is where the record is written, relative to operators/internal/releaseapply.
const File = "published_status_schemas.json"

const (
	tablePath    = "status_schema_fields.json"
	typesPath    = "../../api/v1/delivery_types.go"
	writableName = "EnvironmentReleaseStatusWritableSchemaVersion"
)

// Release is what one release of the operator published.
type Release struct {
	Tag string `json:"tag"`
	// Writable is the newest status schema the release writes: 1 for a release cut before
	// the constant existed.
	Writable int64 `json:"writable"`
	// Table is the release's status schema table, nil for a release cut before it existed.
	Table map[string][]string `json:"table"`
}

// releaseTag is the tag of a published release: a version with no prerelease part.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// writableDeclaration is the declaration of EnvironmentReleaseStatusWritableSchemaVersion.
var writableDeclaration = regexp.MustCompile(`(?m)^const ` + writableName + ` int64 = ([0-9]+)$`)

func main() {
	check := flag.Bool("check", false, "fail when "+File+" is not what the release tags hold")
	release := flag.String("release", "", "also record the current tree as this release, for the release PR")
	flag.Parse()
	if err := run(*check, *release); err != nil {
		fmt.Fprintf(os.Stderr, "genpublished: %v\n", err)
		os.Exit(1)
	}
}

func run(check bool, release string) error {
	releases, err := FromGit()
	if err != nil {
		return err
	}
	if check {
		raw, err := os.ReadFile(File)
		if err != nil {
			return err
		}
		return Check(raw, releases)
	}
	if release != "" {
		current, err := Current(release)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(releases, func(r Release) bool { return r.Tag == release }) {
			return fmt.Errorf("release %s is already tagged", release)
		}
		releases = append(releases, current)
	}
	out, err := Encode(releases)
	if err != nil {
		return err
	}
	return os.WriteFile(File, out, 0o644)
}

// FromGit reads every release tag of the clone the command runs in, in version order.
func FromGit() ([]Release, error) {
	out, err := exec.Command("git", "tag", "--list", "v*").Output()
	if err != nil {
		return nil, fmt.Errorf("list the release tags (run in a clone with the tags: git fetch --tags): %w", err)
	}
	var releases []Release
	for _, tag := range strings.Fields(string(out)) {
		if !releaseTag.MatchString(tag) {
			continue
		}
		r := Release{Tag: tag, Writable: 1}
		raw, ok, err := show(tag, tablePath)
		if err != nil {
			return nil, err
		}
		if ok {
			if err := json.Unmarshal(raw, &r.Table); err != nil {
				return nil, fmt.Errorf("the status schema table of release %s: %w", tag, err)
			}
		}
		if raw, ok, err = show(tag, typesPath); err != nil {
			return nil, err
		}
		if ok {
			if r.Writable, err = writableOf(raw); err != nil {
				return nil, fmt.Errorf("release %s: %w", tag, err)
			}
		}
		releases = append(releases, r)
	}
	if len(releases) == 0 {
		return nil, errors.New("this clone has no release tags: fetch them (git fetch --tags)")
	}
	sortReleases(releases)
	return releases, nil
}

// Current is the current tree recorded as release tag.
func Current(tag string) (Release, error) {
	if !releaseTag.MatchString(tag) {
		return Release{}, fmt.Errorf("%q is not a release tag (vMAJOR.MINOR.PATCH)", tag)
	}
	r := Release{Tag: tag}
	raw, err := os.ReadFile(tablePath)
	if err != nil {
		return Release{}, err
	}
	if err := json.Unmarshal(raw, &r.Table); err != nil {
		return Release{}, fmt.Errorf("the current status schema table: %w", err)
	}
	if raw, err = os.ReadFile(typesPath); err != nil {
		return Release{}, err
	}
	if r.Writable, err = writableOf(raw); err != nil {
		return Release{}, err
	}
	return r, nil
}

// Check says whether raw, the recorded file, is what releases (read from the tags) hold: the
// same entry for every tag, in order, and after them only entries for releases not yet tagged
// that are the current tree.
func Check(raw []byte, releases []Release) error {
	var recorded []Release
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&recorded); err != nil {
		return fmt.Errorf("read %s: %w", File, err)
	}
	want, err := Encode(releases)
	if err != nil {
		return err
	}
	if len(recorded) < len(releases) {
		return fmt.Errorf("%s records %d releases and the clone has %d tags: write it with go run ./genpublished", File, len(recorded), len(releases))
	}
	have, err := Encode(recorded[:len(releases)])
	if err != nil {
		return err
	}
	if !bytes.Equal(have, want) {
		return fmt.Errorf("%s is not what the release tags hold: write it with go run ./genpublished", File)
	}
	for _, r := range recorded[len(releases):] {
		current, err := Current(r.Tag)
		if err != nil {
			return err
		}
		a, _ := Encode([]Release{r})
		b, _ := Encode([]Release{current})
		if !bytes.Equal(a, b) {
			return fmt.Errorf("%s records %s, which is not tagged yet and is not the current tree: write it with go run ./genpublished -release %s", File, r.Tag, r.Tag)
		}
	}
	if !bytes.Equal(raw, mustEncode(recorded)) {
		return fmt.Errorf("%s is not in the form genpublished writes: write it with go run ./genpublished", File)
	}
	return nil
}

// Encode is the file for releases, as indented JSON.
func Encode(releases []Release) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(releases); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func mustEncode(releases []Release) []byte {
	out, err := Encode(releases)
	if err != nil {
		panic(err)
	}
	return out
}

func writableOf(types []byte) (int64, error) {
	m := writableDeclaration.FindSubmatch(types)
	if m == nil {
		return 1, nil
	}
	n, err := strconv.ParseInt(string(m[1]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", writableName, err)
	}
	return n, nil
}

// show is the file at path, relative to operators/internal/releaseapply, in the tree of tag,
// and false when that tree does not hold it.
func show(tag, path string) ([]byte, bool, error) {
	cmd := exec.Command("git", "show", tag+":./"+path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, true, nil
	}
	if msg := stderr.String(); strings.Contains(msg, "exists on disk, but not in") || strings.Contains(msg, "does not exist in") {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("git show %s:./%s: %w: %s", tag, path, err, stderr.String())
}

func sortReleases(releases []Release) {
	slices.SortFunc(releases, func(a, b Release) int { return slices.Compare(versionOf(a.Tag), versionOf(b.Tag)) })
}

// versionOf is the major, minor and patch numbers of a release tag.
func versionOf(tag string) []int {
	var v []int
	for _, part := range strings.Split(strings.TrimPrefix(tag, "v"), ".") {
		n, _ := strconv.Atoi(part)
		v = append(v, n)
	}
	return v
}
