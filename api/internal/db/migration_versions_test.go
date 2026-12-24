// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var migrationFileName = regexp.MustCompile(`^([0-9]{6})_([a-z0-9_]+)\.(up|down)\.sql$`)

// migrationHistory is what the migrations already in the repository break of the rules
// below, and no new migration may: the versions that were never written (3 and 27 to 29,
// skipped long before any database outside development), and the early migrations that
// have no down file.
type migrationHistory struct {
	gaps        map[int]bool
	withoutDown map[int]bool
}

func versionSet(versions ...int) map[int]bool {
	set := map[int]bool{}
	for _, v := range versions {
		set[v] = true
	}
	return set
}

var repositoryHistory = migrationHistory{
	gaps: versionSet(3, 27, 28, 29),
	withoutDown: versionSet(1, 2, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20,
		21, 22, 23, 24, 25, 26, 31, 33),
}

// migrationVersionProblems returns what is wrong with the migration files of dir: a file
// whose name is not <6-digit version>_<name>.<up|down>.sql, a version that two migrations
// share, a version with two files of one direction, a version missing between 1 and the
// highest, and a version without its up or its down. golang-migrate (v4.19.1) is looser:
// it takes any number of digits and any identifier, refuses two files of one version and
// direction only when it runs, and applies only the versions above the database's, so a
// migration that lands below a version already applied is skipped without an error. The
// six digits, the lower-case name, one name per version, versions without a gap and a
// down for every up are this repository's conventions, so a collision or a gap between
// two pull requests fails here instead of at deploy time. history names what the
// repository's existing migrations already break.
func migrationVersionProblems(dir string, history migrationHistory) ([]string, error) {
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
	highest := 0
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
		number, err := strconv.Atoi(version)
		if err != nil {
			return nil, err
		}
		if directions[version]["up"] == 0 {
			problems = append(problems, "version "+version+" has no up migration")
		}
		if directions[version]["down"] == 0 && !history.withoutDown[number] {
			problems = append(problems, "version "+version+" has no down migration")
		}
		highest = max(highest, number)
	}
	for number := 1; number < highest; number++ {
		if version := fmt.Sprintf("%06d", number); names[version] == nil && !history.gaps[number] {
			problems = append(problems, "version "+version+
				" is missing: golang-migrate skips a migration that lands below the database's version")
		}
	}
	return problems, nil
}

// Every migration has a version of its own.
func TestMigrationVersionsAreUnique(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	problems, err := migrationVersionProblems(filepath.Join(filepath.Dir(thisFile), "migrations"), repositoryHistory)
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
		"a migration and its pair":       {[]string{"000001_a.up.sql", "000001_a.down.sql"}, nil},
		"a subdirectory is not a file":   {[]string{"000001_a.up.sql", "000001_a.down.sql", "fixtures/"}, nil},
		"two up files of one version":    {[]string{"000001_a.up.sql", "000001_b.up.sql", "000001_a.down.sql"}, []string{"version 000001 is shared by a and b", "version 000001 has two files of one direction"}},
		"two down files of one version":  {[]string{"000001_a.up.sql", "000001_a.down.sql", "000001_b.down.sql"}, []string{"version 000001 is shared by a and b", "version 000001 has two files of one direction"}},
		"two names, one file each":       {[]string{"000001_a.up.sql", "000001_b.down.sql"}, []string{"version 000001 is shared by a and b"}},
		"a version not of six digits":    {[]string{"103_short.up.sql"}, []string{"103_short.up.sql is not named"}},
		"a name with upper-case letters": {[]string{"000001_New.up.sql"}, []string{"000001_New.up.sql is not named"}},
		"another extension":              {[]string{"000001_a.up.txt"}, []string{"000001_a.up.txt is not named"}},
		"versions from 1 without a gap":  {[]string{"000001_a.up.sql", "000001_a.down.sql", "000002_b.up.sql", "000002_b.down.sql"}, nil},
		"a gap": {[]string{"000001_a.up.sql", "000001_a.down.sql", "000003_c.up.sql", "000003_c.down.sql"},
			[]string{"version 000002 is missing: golang-migrate skips a migration that lands below the database's version"}},
		"a first version above 1": {[]string{"000002_b.up.sql", "000002_b.down.sql"}, []string{"version 000001 is missing"}},
		"an up without its down":  {[]string{"000001_a.up.sql"}, []string{"version 000001 has no down migration"}},
		"a down without its up":   {[]string{"000001_a.down.sql"}, []string{"version 000001 has no up migration"}},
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
			problems, err := migrationVersionProblems(dir, migrationHistory{})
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
	if _, err := migrationVersionProblems(filepath.Join(t.TempDir(), "absent"), migrationHistory{}); err == nil {
		t.Error("a directory that cannot be read gave no error")
	}
}

// The history excuses only what it names: an old gap and an old migration without a
// down pass, the same faults at any other version do not.
func TestMigrationHistoryExcusesOnlyWhatItNames(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"000001_a.up.sql", "000003_c.up.sql", "000003_c.down.sql", "000004_d.up.sql", "000006_f.up.sql", "000006_f.down.sql"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	problems, err := migrationVersionProblems(dir, migrationHistory{gaps: versionSet(2), withoutDown: versionSet(1)})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"version 000004 has no down migration", "version 000005 is missing"}
	if len(problems) != len(want) {
		t.Fatalf("problems = %q, want %q", problems, want)
	}
	joined := strings.Join(problems, "\n")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("problems %q do not report %q", problems, w)
		}
	}
}
