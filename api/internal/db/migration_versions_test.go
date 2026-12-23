// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

var migrationFileName = regexp.MustCompile(`^([0-9]{6})_([a-z0-9_]+)\.(up|down)\.sql$`)

// migrationVersionProblems returns what is wrong with the migration files of dir: a file
// whose name is not <6-digit version>_<name>.<up|down>.sql, a version that two migrations
// share, and a version with two files of one direction. golang-migrate (v4.19.1) is looser:
// it takes any number of digits and any identifier, and refuses two files of one version
// and direction only when it runs. The six digits, the lower-case name and one name per
// version are this repository's conventions, so a collision between two pull requests
// fails here instead of at deploy time. The early migrations have no down file, which
// golang-migrate allows, and so does this check.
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
			sort.Strings(list)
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

// The check itself, one case per rule, each in a directory of its own.
func TestMigrationVersionCheckFindsCollisions(t *testing.T) {
	for name, tc := range map[string]struct {
		files []string
		want  []string
	}{
		"a migration and its pair":       {[]string{"000101_a.up.sql", "000101_a.down.sql"}, nil},
		"a migration without a down":     {[]string{"000101_a.up.sql"}, nil},
		"a subdirectory is not a file":   {[]string{"000101_a.up.sql", "fixtures/"}, nil},
		"two up files of one version":    {[]string{"000101_a.up.sql", "000101_b.up.sql"}, []string{"version 000101 is shared by a and b", "version 000101 has two files of one direction"}},
		"two down files of one version":  {[]string{"000101_a.down.sql", "000101_b.down.sql"}, []string{"version 000101 is shared by a and b", "version 000101 has two files of one direction"}},
		"two names, one file each":       {[]string{"000101_a.up.sql", "000101_b.down.sql"}, []string{"version 000101 is shared by a and b"}},
		"a version not of six digits":    {[]string{"103_short.up.sql"}, []string{"103_short.up.sql is not named"}},
		"a name with upper-case letters": {[]string{"000101_New.up.sql"}, []string{"000101_New.up.sql is not named"}},
		"another extension":              {[]string{"000101_a.up.txt"}, []string{"000101_a.up.txt is not named"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				path := filepath.Join(dir, f)
				var err error
				if strings.HasSuffix(f, "/") {
					err = os.Mkdir(path, 0o700)
				} else {
					err = os.WriteFile(path, nil, 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			problems, err := migrationVersionProblems(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != len(tc.want) {
				t.Fatalf("problems = %q, want %d: %q", problems, len(tc.want), tc.want)
			}
			joined := strings.Join(problems, "\n")
			for _, w := range tc.want {
				if !strings.Contains(joined, w) {
					t.Errorf("problems %q do not report %q", problems, w)
				}
			}
		})
	}
	if _, err := migrationVersionProblems(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("a directory that cannot be read gave no error")
	}
}
