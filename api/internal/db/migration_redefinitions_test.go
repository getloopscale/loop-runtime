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
	"strings"
	"testing"
)

// migrationRedefinitionProblems returns what is wrong with how the up migrations of dir
// redefine functions and triggers. A migration that writes CREATE OR REPLACE FUNCTION, or
// drops and creates a trigger again, from a copy of an older version silently drops what a
// migration in between changed in it: PostgreSQL keeps the last definition and says
// nothing. So a migration that defines a function or a trigger an earlier migration
// already defined names, in a comment line, the migration whose version it starts from:
//
//	-- replaces function delivery_finish_operation from delivery_configuration_operations
//	-- replaces trigger platform_events_event_id on platform_events from platform_event_id_in_payload
//
// and that migration must be the latest earlier one that defined the object. Migrations
// are named without their version, so a renumbering changes no declaration. A function is
// one object whatever its arguments: a new overload of a name is a redefinition too.
// functionRedefinitionProblems checks what a redefinition keeps of the version it
// replaces (its guards, and the body its down gives back); this check makes the version it
// replaces the right one, which a body that keeps every guard and still drops a change
// would pass.
func migrationRedefinitionProblems(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var ups []string
	for _, e := range entries {
		if m := migrationFileName.FindStringSubmatch(e.Name()); m != nil && m[3] == "up" {
			ups = append(ups, e.Name())
		}
	}
	// os.ReadDir sorts by name, and six-digit versions sort in the order golang-migrate
	// applies them.
	lastDefinedBy := map[string]string{} // object -> name of the latest migration defining it
	var problems []string
	for _, file := range ups {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return nil, err
		}
		name := migrationFileName.FindStringSubmatch(file)[2]
		declared := map[string]string{} // object -> migration it says it replaces
		var declaredOrder []string
		for _, line := range strings.Split(string(raw), "\n") {
			if m := replacesDeclaration.FindStringSubmatch(line); m != nil {
				object := m[1] + " " + m[2]
				if m[3] != "" {
					object += " on " + m[3]
				}
				if _, seen := declared[object]; !seen {
					declaredOrder = append(declaredOrder, object)
				}
				declared[object] = m[4]
			}
		}
		defined := definedObjects(stripSQLCommentsAndStrings(string(raw)))
		isDefined := map[string]bool{}
		for _, object := range defined {
			isDefined[object] = true
			last, before := lastDefinedBy[object]
			from, says := declared[object]
			switch {
			case before && !says:
				problems = append(problems, fmt.Sprintf("%s redefines %s, last defined by %s, and names no version: add -- replaces %s from %s",
					file, object, last, object, last))
			case before && from != last:
				problems = append(problems, fmt.Sprintf("%s replaces %s from %s, but %s redefined it after that",
					file, object, from, last))
			}
		}
		for _, object := range declaredOrder {
			switch {
			case !isDefined[object]:
				problems = append(problems, fmt.Sprintf("%s declares it replaces %s but does not define it", file, object))
			case lastDefinedBy[object] == "":
				problems = append(problems, fmt.Sprintf("%s declares it replaces %s, which no earlier migration defines", file, object))
			}
		}
		for _, object := range defined {
			lastDefinedBy[object] = name
		}
	}
	return problems, nil
}

var (
	replacesDeclaration = regexp.MustCompile(`^\s*--\s*replaces\s+(function|trigger)\s+([a-z_][a-z0-9_]*)(?:\s+on\s+([a-z_][a-z0-9_]*))?\s+from\s+([a-z0-9_]+)\s*$`)
	redefinedTrigger    = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:CONSTRAINT\s+)?TRIGGER\s+([a-z_][a-z0-9_]*)\s[^;]*?\bON\s+(?:public\.)?([a-z_][a-z0-9_]*)`)
)

// definedObjects lists, in order and once each, the functions and triggers sql defines.
func definedObjects(sql string) []string {
	type found struct {
		at     int
		object string
	}
	var all []found
	// functionDefinition is the check of a redefinition's guards
	// (migration_function_redefinition_test.go); the name is its second group.
	for _, m := range functionDefinition.FindAllStringSubmatchIndex(sql, -1) {
		all = append(all, found{m[0], "function " + strings.ToLower(sql[m[4]:m[5]])})
	}
	for _, m := range redefinedTrigger.FindAllStringSubmatchIndex(sql, -1) {
		all = append(all, found{m[0], "trigger " + strings.ToLower(sql[m[2]:m[3]]) + " on " + strings.ToLower(sql[m[4]:m[5]])})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at < all[j].at })
	var objects []string
	seen := map[string]bool{}
	for _, f := range all {
		if !seen[f.object] {
			seen[f.object] = true
			objects = append(objects, f.object)
		}
	}
	return objects
}

// stripSQLCommentsAndStrings blanks the comments and the single-quoted strings of sql, so a
// name written in either is not taken for a definition. Dollar-quoted bodies stay: a
// function body is code, and the strings in it are blanked like any other.
func stripSQLCommentsAndStrings(sql string) string {
	out := []byte(sql)
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == '-' && i+1 < len(out) && out[i+1] == '-':
			for ; i < len(out) && out[i] != '\n'; i++ {
				out[i] = ' '
			}
		case out[i] == '/' && i+1 < len(out) && out[i+1] == '*':
			for ; i < len(out) && (out[i] != '*' || i+1 >= len(out) || out[i+1] != '/'); i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
			if i+1 < len(out) {
				out[i], out[i+1] = ' ', ' '
				i++
			}
		case out[i] == '\'':
			out[i] = ' '
			for i++; i < len(out); i++ {
				if out[i] == '\'' {
					if i+1 < len(out) && out[i+1] == '\'' {
						out[i], out[i+1] = ' ', ' '
						i++
						continue
					}
					out[i] = ' '
					break
				}
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
		}
	}
	return string(out)
}

// Every redefinition in the repository's migrations names the version it starts from.
func TestMigrationsNameTheVersionTheyRedefine(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	problems, err := migrationRedefinitionProblems(filepath.Join(filepath.Dir(thisFile), "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

const (
	fnFirst  = "CREATE FUNCTION finish_operation(p INT) RETURNS INT LANGUAGE sql AS $$ SELECT 1 $$;\n"
	fnSecond = "CREATE OR REPLACE FUNCTION public.finish_operation(p INT) RETURNS INT LANGUAGE sql AS $$ SELECT 2 $$;\n"
	trigger  = "CREATE TRIGGER stamp\n    BEFORE INSERT ON events\n    FOR EACH ROW EXECUTE FUNCTION stamp_event();\n"
)

// The check itself, one case per rule. The case of 2026-12-29: a rollback migration
// rebased above the configuration operations started from the refusal codes' version of
// the function and would have dropped the configuration operations' change without an
// error.
func TestMigrationRedefinitionCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"a first definition declares nothing": {
			files: map[string]string{"000001_refusal_codes.up.sql": fnFirst},
		},
		"a redefinition from the latest version": {
			files: map[string]string{
				"000001_refusal_codes.up.sql":            fnFirst,
				"000002_configuration_operations.up.sql": "-- replaces function finish_operation from refusal_codes\n" + fnSecond,
			},
		},
		"a redefinition from a version a later migration replaced": {
			files: map[string]string{
				"000001_refusal_codes.up.sql":            fnFirst,
				"000002_configuration_operations.up.sql": "-- replaces function finish_operation from refusal_codes\n" + fnSecond,
				"000003_rollback.up.sql":                 "-- replaces function finish_operation from refusal_codes\n" + fnSecond,
			},
			want: []string{"000003_rollback.up.sql replaces function finish_operation from refusal_codes, but configuration_operations redefined it after that"},
		},
		"a redefinition that names no version": {
			files: map[string]string{
				"000001_refusal_codes.up.sql": fnFirst,
				"000002_rollback.up.sql":      fnSecond,
			},
			want: []string{"000002_rollback.up.sql redefines function finish_operation, last defined by refusal_codes, and names no version: add -- replaces function finish_operation from refusal_codes"},
		},
		"a declaration of an object the migration does not define": {
			files: map[string]string{
				"000001_refusal_codes.up.sql": fnFirst,
				"000002_rollback.up.sql":      "-- replaces function finish_operation from refusal_codes\nSELECT 1;\n",
			},
			want: []string{"000002_rollback.up.sql declares it replaces function finish_operation but does not define it"},
		},
		"a declaration of an object no earlier migration defined": {
			files: map[string]string{
				"000001_refusal_codes.up.sql": "-- replaces function finish_operation from nothing\n" + fnFirst,
			},
			want: []string{"000001_refusal_codes.up.sql declares it replaces function finish_operation, which no earlier migration defines"},
		},
		"a trigger created again names the version": {
			files: map[string]string{
				"000001_events.up.sql":  trigger,
				"000002_restamp.up.sql": "DROP TRIGGER stamp ON events;\n" + trigger,
			},
			want: []string{"000002_restamp.up.sql redefines trigger stamp on events, last defined by events, and names no version: add -- replaces trigger stamp on events from events"},
		},
		"a trigger of the same name on another table is another object": {
			files: map[string]string{
				"000001_events.up.sql": trigger,
				"000002_audit.up.sql":  strings.Replace(trigger, "ON events", "ON audit", 1),
			},
		},
		"a down migration restores an older version": {
			files: map[string]string{
				"000001_refusal_codes.up.sql":              fnFirst,
				"000002_configuration_operations.up.sql":   "-- replaces function finish_operation from refusal_codes\n" + fnSecond,
				"000002_configuration_operations.down.sql": fnSecond,
			},
		},
		"a name in a comment or a string defines nothing": {
			files: map[string]string{
				"000001_refusal_codes.up.sql": fnFirst,
				"000002_notes.up.sql":         "-- CREATE OR REPLACE FUNCTION finish_operation(p INT) is 000001's\nSELECT 'CREATE FUNCTION finish_operation(';\n",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for f, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			problems, err := migrationRedefinitionProblems(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != len(tc.want) {
				t.Fatalf("problems = %q, want %q", problems, tc.want)
			}
			for i, w := range tc.want {
				if problems[i] != w {
					t.Errorf("problem %d = %q, want %q", i, problems[i], w)
				}
			}
		})
	}
	if _, err := migrationRedefinitionProblems(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("a directory that cannot be read gave no error")
	}
}
