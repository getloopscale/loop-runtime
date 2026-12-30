// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// kindShardList is the part of every kind test and mutant, with the seconds each took.
const kindShardList = "../kindtest/testdata/kind-shards.tsv"

// kindPartCeiling bounds the estimated go test time of one part: the 110 s canary test plus the
// set-up of the package. A part above it is the blind split again.
const kindPartCeiling = 150.0

const kindMutants = "TestMutationsAreCaught"

var updateKindShards = flag.String("update-kind-shards", "",
	"comma-separated absolute paths of the -v logs of every cell shard of one run of the kind job: "+
		"write "+kindShardList+" from the seconds they measured")

type kindShard struct {
	part    int
	name    string // a test, or TestMutationsAreCaught/<mutant>
	seconds float64
}

// kindMutantNames reads the names of the mutants table of operators/internal/kindtest.
func kindMutantNames(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../kindtest/mutation_test.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "mutants" || len(vs.Values) != 1 {
				continue
			}
			table, ok := vs.Values[0].(*ast.CompositeLit)
			if !ok {
				t.Fatal("kindtest's mutants is not a composite literal")
			}
			for _, elt := range table.Elts {
				m, ok := elt.(*ast.CompositeLit)
				if !ok {
					t.Fatal("a mutant of kindtest's table is not a composite literal")
				}
				name := ""
				for _, field := range m.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if key, isIdent := kv.Key.(*ast.Ident); ok && isIdent && key.Name == "Name" {
						lit, isLit := kv.Value.(*ast.BasicLit)
						if !isLit || lit.Kind != token.STRING {
							t.Fatal("a mutant of kindtest's table has a Name that is not a string literal")
						}
						name, _ = strconv.Unquote(lit.Value)
					}
				}
				if name == "" {
					t.Fatal("a mutant of kindtest's table has no Name")
				}
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		t.Fatal("found no mutant in kindtest's mutants table")
	}
	return names
}

func readKindShards(t *testing.T) []kindShard {
	t.Helper()
	raw, err := os.ReadFile(kindShardList)
	if err != nil {
		t.Fatal(err)
	}
	var rows []kindShard
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("%s:%d: %q is not <part>\\t<name>\\t<seconds>", kindShardList, i+1, line)
		}
		part, err1 := strconv.Atoi(fields[0])
		seconds, err2 := strconv.ParseFloat(fields[2], 64)
		if err1 != nil || err2 != nil || part < 0 || seconds <= 0 {
			t.Fatalf("%s:%d: %q has no part of 0 or more or no seconds above 0", kindShardList, i+1, line)
		}
		rows = append(rows, kindShard{part, fields[1], seconds})
	}
	return rows
}

// The list gives each kind test (but TestMain, the mutation test and the sequences shard's
// tests) and each mutant exactly one of the count parts, no part runs out of the ceiling, and
// part-pattern.sh turns it into the run pattern and mutant names of each part.
func checkKindShardList(t *testing.T, tests, sequences map[string]bool, count int) {
	t.Helper()
	if *updateKindShards != "" {
		writeKindShards(t, tests, sequences, count)
	}
	want := map[string]bool{}
	for name := range tests {
		if name != "TestMain" && name != kindMutants && !sequences[name] {
			want[name] = true
		}
	}
	for _, name := range kindMutantNames(t) {
		want[kindMutants+"/"+name] = true
	}
	seen := map[string]int{}
	load := make([]float64, count)
	for _, row := range readKindShards(t) {
		seen[row.name]++
		if !want[row.name] {
			t.Errorf("%s names %s, which is no kind test or mutant a cell shard runs", kindShardList, row.name)
		}
		if row.part >= count {
			t.Errorf("%s puts %s in part %d, and the cell shards are parts 0 to %d", kindShardList, row.name, row.part, count-1)
			continue
		}
		load[row.part] += row.seconds
	}
	for name := range want {
		if seen[name] != 1 {
			t.Errorf("%s gives %s %d parts, want exactly 1 (go test -run TestKindShardsSplitTheTestsOnce -update-kind-shards <logs>)",
				kindShardList, name, seen[name])
		}
	}
	for p, seconds := range load {
		if seconds > kindPartCeiling {
			t.Errorf("part %d holds %.0f s of tests and mutants, above the %.0f s ceiling", p, seconds, kindPartCeiling)
		}
	}

	// What part-pattern.sh hands each shard covers the list once.
	pattern := regexp.MustCompile(`^\^\(([A-Za-z0-9_|]+)\)\$$`)
	ran := map[string]int{}
	for p := range count {
		out, err := exec.Command("bash", "../../../infra/tests/kind/operator-apply/part-pattern.sh", kindShardList, fmt.Sprint(p)).Output()
		if err != nil {
			t.Fatalf("part-pattern.sh %d: %v", p, err)
		}
		pm := pattern.FindStringSubmatch(strings.TrimSpace(string(out)))
		if pm == nil {
			t.Fatalf("part %d: %q is not ^(TestA|TestB)$", p, out)
		}
		hasMutants := false
		for _, name := range strings.Split(pm[1], "|") {
			if name == kindMutants {
				hasMutants = true
				continue
			}
			ran[name]++
		}
		out, err = exec.Command("bash", "../../../infra/tests/kind/operator-apply/part-pattern.sh", "--mutants", kindShardList, fmt.Sprint(p)).Output()
		if err != nil {
			t.Fatalf("part-pattern.sh --mutants %d: %v", p, err)
		}
		var mutants []string
		for _, line := range strings.Split(string(out), "\n") {
			if line != "" {
				mutants = append(mutants, line)
			}
		}
		if hasMutants != (len(mutants) > 0) {
			t.Errorf("part %d: the run pattern names %s = %v, with %d mutants", p, kindMutants, hasMutants, len(mutants))
		}
		for _, m := range mutants {
			ran[kindMutants+"/"+m]++
		}
	}
	for name := range want {
		if ran[name] != 1 {
			t.Errorf("part-pattern.sh hands %s to %d shards, want 1", name, ran[name])
		}
	}
}

var (
	kindPassLine = regexp.MustCompile(`--- (?:PASS|FAIL): (Test[A-Za-z0-9_]*)(?:/(\S+))? \(([0-9.]+)s\)`)
)

// writeKindShards measures every test and mutant from the logs of one run and splits them by
// LPT. A top-level test's time is its own. The mutants of a part run one at a time
// (TestMutationsAreCaught's Parallel: 1) from the same start, so go test reports each with
// the time until it ended: a mutant's own time is the gap to the one that ended before it.
func writeKindShards(t *testing.T, tests, sequences map[string]bool, count int) {
	t.Helper()
	mutantNames := map[string]string{} // the subtest name go test prints -> the table's name
	for _, name := range kindMutantNames(t) {
		mutantNames[strings.ReplaceAll(name, " ", "_")] = name
	}
	measured := map[string]float64{}
	for _, path := range strings.Split(*updateKindShards, ",") {
		raw, err := os.ReadFile(path) //nolint:gosec // G304: the log the developer names
		if err != nil {
			t.Fatal(err)
		}
		var ends []float64
		ended := map[float64][]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			m := kindPassLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			seconds, _ := strconv.ParseFloat(m[3], 64)
			switch {
			case m[1] == kindMutants && m[2] != "":
				name, ok := mutantNames[m[2]]
				if !ok {
					t.Fatalf("%s: mutant %s is not in kindtest's table", path, m[2])
				}
				ends = append(ends, seconds)
				ended[seconds] = append(ended[seconds], name)
			case m[2] == "" && m[1] != kindMutants:
				measured[m[1]] = seconds
			}
		}
		sort.Float64s(ends)
		ends = slices.Compact(ends)
		previous := 0.0
		for _, end := range ends {
			for _, name := range ended[end] {
				measured[kindMutants+"/"+name] = (end - previous) / float64(len(ended[end]))
			}
			previous = end
		}
	}
	var items []kindShard
	for name := range tests {
		if name != "TestMain" && name != kindMutants && !sequences[name] {
			items = append(items, kindShard{name: name, seconds: measured[name]})
		}
	}
	for _, name := range mutantNames {
		items = append(items, kindShard{name: kindMutants + "/" + name, seconds: measured[kindMutants+"/"+name]})
	}
	for i := range items {
		if items[i].seconds <= 0 {
			t.Fatalf("the logs measured no time for %s: give the logs of every cell shard of one run", items[i].name)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].seconds != items[j].seconds {
			return items[i].seconds > items[j].seconds
		}
		return items[i].name < items[j].name
	})
	load := make([]float64, count)
	for i := range items {
		least := 0
		for p := range load {
			if load[p] < load[least] {
				least = p
			}
		}
		items[i].part = least
		load[least] += items[i].seconds
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].part != items[j].part {
			return items[i].part < items[j].part
		}
		return items[i].name < items[j].name
	})
	var b strings.Builder
	b.WriteString("# part\tname\tseconds: the part of each kind test and mutant, longest first to the part\n")
	b.WriteString("# with the least so far. Written by go test ./internal/releaseprop/ -run\n")
	b.WriteString("# TestKindShardsSplitTheTestsOnce -update-kind-shards <the -v logs of every cell shard of one run>.\n")
	for _, item := range items {
		fmt.Fprintf(&b, "%d\t%s\t%.2f\n", item.part, item.name, item.seconds)
	}
	if err := os.WriteFile(kindShardList, []byte(b.String()), 0o644); err != nil { //nolint:gosec // G306: a list in the repository
		t.Fatal(err)
	}
	t.Logf("wrote %s: parts measured at %.0f s", kindShardList, load)
}
