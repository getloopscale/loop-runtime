// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Regression-lock: every TLC configuration under formal/ gives a value to every
// constant its module declares, the modules it extends included.
//
// A constant added to formal/delivery/ApplyDesign.tla (GStatusFenced, #1546) was
// written into the configurations apply_design_configs.py generates, and not into
// the two hand-written ones of AlternationReach.tla, which extends ApplyDesign. TLC
// refused both (exit 151) in the quick profile, after twenty minutes of CI. This
// test finds such a configuration in seconds.
package repoinvariants

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// checkLine is a line of formal/delivery/check.sh that checks a configuration
// against a module: `check <config> <Module> <expected> <minutes>`.
var checkLine = regexp.MustCompile(`^\s*check\s+([A-Za-z0-9_.-]+)\s+([A-Z][A-Za-z0-9_]*)\s`)

// cfgAssignment is an assignment of a constant in a TLC configuration: `Name = v`
// or `Name <- Def`, alone on its line or after CONSTANT(S).
var cfgAssignment = regexp.MustCompile(`(?m)^\s*(?:CONSTANTS?\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:=|<-)`)

// tlaComments matches the comments of a TLA+ module: `\*` to the end of the line
// and `(* ... *)`.
var tlaComments = regexp.MustCompile(`(?s)\(\*.*?\*\)|\\\*[^\n]*`)

// tlaToken matches the tokens a CONSTANT declaration and an EXTENDS are made of.
var tlaToken = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*|\(_(?:\s*,\s*_)*\)|,|\S`)

func TestEveryTLCConfigurationAssignsEveryConstantOfItsModule(t *testing.T) {
	root := qtestutil.MustRepoRoot()
	delivery := filepath.Join(root, "formal", "delivery")
	sources := filepath.Join(root, "formal", "sources")

	type config struct{ dir, name, module string }
	var configs []config
	for _, c := range scriptChecks(t, filepath.Join(delivery, "check.sh")) {
		configs = append(configs, config{delivery, c[0], c[1]})
	}
	for _, line := range readLines(t, filepath.Join(delivery, "apply-design-checks.txt")) {
		if f := strings.Fields(line); len(f) == 3 {
			configs = append(configs, config{delivery, f[1], "ApplyDesign"})
		}
	}
	// formal/sources/check.sh checks every configuration against SourceObjects.tla.
	for _, name := range sourcesChecks(t, filepath.Join(sources, "check.sh")) {
		configs = append(configs, config{sources, name, "SourceObjects"})
	}
	// A guard that read no configuration has verified nothing.
	if len(configs) < 100 {
		t.Fatalf("read %d checks of formal/, want the scripts' hundreds: the parser of check.sh broke", len(configs))
	}

	declared := map[string][]string{}
	for _, c := range configs {
		key := filepath.Join(c.dir, c.module)
		if _, ok := declared[key]; !ok {
			declared[key] = moduleConstants(t, c.dir, c.module, map[string]bool{})
		}
		raw, err := os.ReadFile(filepath.Join(c.dir, c.name+".cfg"))
		if err != nil {
			t.Errorf("%s checks %s.cfg, which cannot be read: %v", c.module, c.name, err)
			continue
		}
		assigned := map[string]bool{}
		for _, m := range cfgAssignment.FindAllStringSubmatch(stripCfgComments(string(raw)), -1) {
			assigned[m[1]] = true
		}
		for _, name := range declared[key] {
			if !assigned[name] {
				t.Errorf("%s.cfg gives no value to %s, a constant of %s (or of a module it extends): TLC refuses it",
					filepath.Join(filepath.Base(c.dir), c.name), name, c.module)
			}
		}
	}
}

// scriptChecks returns the configuration and module of each check line of script.
func scriptChecks(t *testing.T, script string) [][2]string {
	t.Helper()
	var out [][2]string
	for _, line := range readLines(t, script) {
		if m := checkLine.FindStringSubmatch(line); m != nil {
			out = append(out, [2]string{m[1], m[2]})
		}
	}
	return out
}

// sourcesChecks returns the configuration of each check line of formal/sources/check.sh:
// `check <config> <expected> <minutes>`.
func sourcesChecks(t *testing.T, script string) []string {
	t.Helper()
	var out []string
	for _, line := range readLines(t, script) {
		if f := strings.Fields(line); len(f) == 4 && f[0] == "check" {
			out = append(out, f[1])
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s: no check line read", script)
	}
	return out
}

// moduleConstants returns the constants module declares and those of the modules it
// extends that live in dir (the standard modules declare none a configuration sets).
func moduleConstants(t *testing.T, dir, module string, seen map[string]bool) []string {
	t.Helper()
	if seen[module] {
		return nil
	}
	seen[module] = true
	raw, err := os.ReadFile(filepath.Join(dir, module+".tla"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	tokens := tlaToken.FindAllString(tlaComments.ReplaceAllString(string(raw), " "), -1)
	var out []string
	for i := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "EXTENDS":
			for j := i + 1; j < len(tokens); j += 2 {
				out = append(out, moduleConstants(t, dir, tokens[j], seen)...)
				if j+1 >= len(tokens) || tokens[j+1] != "," {
					i = j
					break
				}
			}
		case "CONSTANT", "CONSTANTS":
			for j := i + 1; j < len(tokens); j++ {
				out = append(out, tokens[j])
				if j+1 < len(tokens) && strings.HasPrefix(tokens[j+1], "(_") {
					j++
				}
				if j+1 >= len(tokens) || tokens[j+1] != "," {
					i = j
					break
				}
				j++
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stripCfgComments removes the comments of a TLC configuration.
func stripCfgComments(s string) string {
	return tlaComments.ReplaceAllString(s, " ")
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // G304: a file of formal/ in this checkout
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		out = append(out, s.Text())
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
