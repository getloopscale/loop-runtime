// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package contract

import (
	"bufio"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// M1.4 T2.1 — consumer-driven contract (cli ↔ engine).
//
// The CLI, now in the loop-cli repository, is the consumer; the engine is the producer. These
// tests assert the engine's published spec (engine.yaml) covers every path the
// CLI depends on, so a producer change that drops/renames a consumer route fails
// here BEFORE the CLI breaks at runtime (ROADMAP low-coupling guarantee #1). The list in
// testdata is what the CLI consumes; keeping it in step with the CLI's source is the
// consumer's side of the contract, in the CLI's repository (getloopscale/loop-cli#139).

const cliPathsFile = "testdata/cli-consumed-paths.txt"

// braceParm matches a path parameter, {id} or {name}, which the comparisons reduce to {}.
var braceParm = regexp.MustCompile(`\{[^}]*\}`)

func readCLIPathList(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open(cliPathsFile)
	if err != nil {
		t.Fatalf("open %s: %v", cliPathsFile, err)
	}
	defer f.Close()
	set := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		set[line] = true
	}
	return set
}

// specPathSetNormalized loads engine.yaml and returns its paths in {}-normalized form.
func specPathSetNormalized(t *testing.T) map[string]bool {
	t.Helper()
	doc := loadSpec(t)
	set := map[string]bool{}
	for p := range doc.Paths.Map() {
		set[braceParm.ReplaceAllString(p, "{}")] = true
	}
	return set
}

// (1) every CLI-needed path is present in the engine spec.
func TestCLIConsumer_AllPathsInSpec(t *testing.T) {
	want := readCLIPathList(t)
	spec := specPathSetNormalized(t)
	var missing []string
	for p := range want {
		if !spec[p] {
			missing = append(missing, p)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("engine.yaml is missing %d CLI-consumed path(s): %v", len(missing), missing)
	}
}
