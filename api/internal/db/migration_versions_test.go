// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var migrationFileName = regexp.MustCompile(`^([0-9]{6})_([a-z0-9_]+)\.(up|down)\.sql$`)

// migrationVersionProblems returns what is wrong with the migration files of dir: a file
// whose name is not <version>_<name>.<up|down>.sql, a version that two migrations share
// (golang-migrate refuses the directory only when it runs), and a version with two files
// of one direction. The early migrations have no down file, so a missing one is allowed.
func migrationVersionProblems(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := map[string]map[string]bool{}     // version -> migration names
	directions := map[string]map[string]int{} // version -> direction -> files
	var problems []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := migrationFileName.FindStringSubmatch(e.Name())
		if m == nil {
			problems = append(problems, e.Name()+" is not named <6-digit version>_<name>.<up|down>.sql")
			continue
		}
		version, name, direction := m[1], m[2], m[3]
		if names[version] == nil {
			names[version], directions[version] = map[string]bool{}, map[string]int{}
		}
		names[version][name] = true
		directions[version][direction]++
	}
	for version, ns := range names {
		if len(ns) > 1 {
			var list []string
			for n := range ns {
				list = append(list, n)
			}
			problems = append(problems, "version "+version+" is shared by "+strings.Join(list, " and "))
		}
		if directions[version]["up"] > 1 || directions[version]["down"] > 1 {
			problems = append(problems, "version "+version+" has two files of one direction")
		}
	}
	return problems, nil
}

// Every migration has a version of its own.
func TestMigrationVersionsAreUnique(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	problems, err := migrationVersionProblems(filepath.Join(filepath.Dir(thisFile), "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// The check itself finds a shared version and a misnamed file, and allows a migration
// without a down file.
func TestMigrationVersionCheckFindsCollisions(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"000101_status_version.up.sql", "000101_status_version.down.sql",
		"000101_unplaced_epoch.up.sql", "000101_unplaced_epoch.down.sql",
		"000102_only_up.up.sql",
		"103_short.up.sql",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	problems, err := migrationVersionProblems(dir)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"version 000101 is shared by", "version 000101 has two files of one direction", "103_short.up.sql is not named"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems %q do not report %q", problems, want)
		}
	}
	if len(problems) != 3 {
		t.Errorf("problems = %q, want exactly three", problems)
	}
}
