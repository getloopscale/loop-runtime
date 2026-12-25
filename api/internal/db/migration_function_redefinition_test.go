// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A migration that redefines a function with CREATE OR REPLACE replaces the body every
// earlier migration left, and git sees no conflict when two pull requests each redefine
// the same function in a file of their own. Two faults follow, and both pass every test
// that does not exercise the lost guard:
//
//   - the down of the migration restores a body older than the one it replaced, so a
//     rollback takes away what a migration in between added;
//   - a later migration drops a guard of the body it replaces, because it was written
//     against an older one.
//
// The check reads the migration files only. A function is known by its name. Its guards
// are the SQLSTATEs its body raises (USING ERRCODE = '...'). A migration that drops a
// guard on purpose says so, with the reason, in a comment of its up file:
//
//	-- guard removed: <function> <SQLSTATE>: <reason>
var (
	functionDefinition = regexp.MustCompile(`(?i)\bCREATE\s+(OR\s+REPLACE\s+)?FUNCTION\s+(?:public\.)?([a-z_][a-z0-9_]*)\s*\(`)
	dollarQuote        = regexp.MustCompile(`\$[A-Za-z_]*\$`)
	raisedCode         = regexp.MustCompile(`(?i)ERRCODE\s*=\s*'([0-9A-Z]{5})'`)
	removedGuard       = regexp.MustCompile(`(?m)^[ \t]*--[ \t]*guard removed:[ \t]*([a-z_][a-z0-9_]*)[ \t]+([0-9A-Z]{5}):[ \t]*(\S.*)$`)
	lineComment        = regexp.MustCompile(`--[^\n]*`)
	blank              = regexp.MustCompile(`\s+`)
)

// functionDef is one CREATE FUNCTION statement of a migration file.
type functionDef struct {
	name    string
	replace bool
	text    string // the statement as normalizedDefinition writes it
	guards  map[string]bool
}

// functionDefs returns the functions a migration file defines, in file order. Comments are
// dropped first, so a statement quoted in one is not read as a definition.
func functionDefs(sql string) []functionDef {
	sql = lineComment.ReplaceAllString(sql, "")
	var defs []functionDef
	for _, m := range functionDefinition.FindAllStringSubmatchIndex(sql, -1) {
		start := m[0]
		rest := sql[start:]
		end := len(rest)
		if open := dollarQuote.FindStringIndex(rest); open != nil {
			tag := rest[open[0]:open[1]]
			if closing := strings.Index(rest[open[1]:], tag); closing >= 0 {
				after := open[1] + closing + len(tag)
				if semi := strings.Index(rest[after:], ";"); semi >= 0 {
					end = after + semi + 1
				}
			}
		}
		stmt := rest[:end]
		guards := map[string]bool{}
		for _, g := range raisedCode.FindAllStringSubmatch(stmt, -1) {
			guards[strings.ToUpper(g[1])] = true
		}
		defs = append(defs, functionDef{
			name:    strings.ToLower(sql[m[4]:m[5]]),
			replace: m[2] >= 0,
			text:    normalizedDefinition(stmt[m[1]-start:], sql[m[4]:m[5]]),
			guards:  guards,
		})
	}
	return defs
}

// normalizedDefinition is a function's statement as two definitions are compared: the
// header written one way whether it creates or replaces, and blanks collapsed. tail is
// the statement after "FUNCTION <name>(", its comments already dropped.
func normalizedDefinition(tail, name string) string {
	return "FUNCTION " + strings.ToLower(name) + "(" + strings.TrimSpace(blank.ReplaceAllString(tail, " "))
}

type migrationPair struct {
	version int
	up      string
	down    string
	hasDown bool
}

// functionRedefinitionProblems returns, for the migrations of dir in version order, every
// CREATE OR REPLACE FUNCTION whose down does not restore the latest earlier body of that
// function, or restores an older one, and every redefinition that drops a guard of the
// latest earlier body without declaring it.
func functionRedefinitionProblems(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	pairs := map[int]*migrationPair{}
	for _, e := range entries {
		m := migrationFileName.FindStringSubmatch(e.Name())
		if e.IsDir() || m == nil {
			continue
		}
		version, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		p := pairs[version]
		if p == nil {
			p = &migrationPair{version: version}
			pairs[version] = p
		}
		if m[3] == "up" {
			p.up = string(raw)
		} else {
			p.down, p.hasDown = string(raw), true
		}
	}
	versions := make([]int, 0, len(pairs))
	for v := range pairs {
		versions = append(versions, v)
	}
	sort.Ints(versions)

	history := map[string][]functionDef{} // every body each function had, oldest first
	var problems []string
	for _, v := range versions {
		p := pairs[v]
		declared := map[string]bool{}
		for _, r := range removedGuard.FindAllStringSubmatch(p.up, -1) {
			declared[strings.ToLower(r[1])+" "+strings.ToUpper(r[2])] = true
		}
		restored := map[string][]string{}
		for _, d := range functionDefs(p.down) {
			restored[d.name] = append(restored[d.name], d.text)
		}
		defs := functionDefs(p.up)
		seen := map[string]bool{}
		for _, d := range defs {
			earlier := history[d.name]
			if len(earlier) == 0 || seen[d.name] {
				continue
			}
			seen[d.name] = true
			latest := earlier[len(earlier)-1]
			var lost []string
			for g := range latest.guards {
				if !d.guards[g] && !declared[d.name+" "+g] {
					lost = append(lost, g)
				}
			}
			sort.Strings(lost)
			for _, g := range lost {
				problems = append(problems, migrationLabel(v)+" redefines "+d.name+" without the guard "+g+
					" of its latest earlier body: keep it, or declare `-- guard removed: "+d.name+" "+g+": <reason>`")
			}
			if !d.replace || !p.hasDown {
				continue
			}
			bodies := restored[d.name]
			if containsText(bodies, latest.text) {
				continue
			}
			older := false
			for _, e := range earlier[:len(earlier)-1] {
				if containsText(bodies, e.text) {
					older = true
				}
			}
			switch {
			case older:
				problems = append(problems, migrationLabel(v)+" down restores an older body of "+d.name+
					" than the one its up replaced")
			default:
				problems = append(problems, migrationLabel(v)+" down does not restore the body of "+d.name+
					" its up replaced")
			}
		}
		for _, d := range defs {
			history[d.name] = append(history[d.name], d)
		}
	}
	return problems, nil
}

func migrationLabel(version int) string {
	return "migration " + strconv.Itoa(1000000 + version)[1:]
}

func containsText(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Every redefinition in the repository keeps what the body it replaces guarded, and its
// down gives that body back.
func TestMigrationFunctionRedefinitionsKeepTheLatestBody(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	problems, err := functionRedefinitionProblems(filepath.Join(filepath.Dir(thisFile), "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// fn is a migration's definition of f whose body raises each code given.
func fn(replace bool, marker string, codes ...string) string {
	head := "CREATE FUNCTION"
	if replace {
		head = "CREATE OR REPLACE FUNCTION"
	}
	body := "BEGIN\n    PERFORM '" + marker + "';\n"
	for _, c := range codes {
		body += "    RAISE EXCEPTION 'refused' USING ERRCODE = '" + c + "';\n"
	}
	return head + " f(p_id UUID)\nRETURNS VOID\nLANGUAGE plpgsql\nAS $$\n" + body + "END\n$$;\n"
}

// The check itself, one case per rule, each in a directory of its own.
func TestMigrationFunctionRedefinitionCheckFindsLostBodies(t *testing.T) {
	first := fn(false, "first", "LD001")
	second := fn(true, "second", "LD001", "LD002")
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"a down that restores the body its up replaced": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
		}, nil},
		"a comment or the header's OR REPLACE is no other body": {map[string]string{
			"000001_a.up.sql": "-- the first\n" + first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": strings.Replace(first, "CREATE FUNCTION", "-- given back\nCREATE OR REPLACE FUNCTION", 1),
		}, nil},
		"a down that restores an older body": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": fn(true, "third", "LD001", "LD002"), "000003_c.down.sql": first,
		}, []string{"migration 000003 down restores an older body of f than the one its up replaced"}},
		"a down that restores no body": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": "SELECT 1;",
		}, []string{"migration 000002 down does not restore the body of f its up replaced"}},
		"a redefinition without a guard of the latest body": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": fn(true, "third", "LD001", "LD003"), "000003_c.down.sql": second,
		}, []string{"migration 000003 redefines f without the guard LD002 of its latest earlier body"}},
		"a guard removed with its reason": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": "-- guard removed: f LD002: the table it guarded is gone\n" + fn(true, "third", "LD001"), "000003_c.down.sql": second,
		}, nil},
		"a guard removed without a reason": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": "-- guard removed: f LD002:\n" + fn(true, "third", "LD001"), "000003_c.down.sql": second,
		}, []string{"migration 000003 redefines f without the guard LD002"}},
		"a removal declared for another function": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": "-- guard removed: g LD002: not this one\n" + fn(true, "third", "LD001"), "000003_c.down.sql": second,
		}, []string{"migration 000003 redefines f without the guard LD002"}},
		"a removal declared in the down only": {map[string]string{
			"000001_a.up.sql": first, "000001_a.down.sql": "DROP FUNCTION f(UUID);",
			"000002_b.up.sql": second, "000002_b.down.sql": first,
			"000003_c.up.sql": fn(true, "third", "LD001"), "000003_c.down.sql": "-- guard removed: f LD002: said too late\n" + second,
		}, []string{"migration 000003 redefines f without the guard LD002"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for f, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			problems, err := functionRedefinitionProblems(dir)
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
	if _, err := functionRedefinitionProblems(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("a directory that cannot be read gave no error")
	}
}
