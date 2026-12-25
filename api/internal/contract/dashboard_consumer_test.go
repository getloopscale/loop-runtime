// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package contract

import (
	"bufio"
	"os"
	"sort"
	"strings"
	"testing"
)

// M10 T2.1 — consumer-driven contract (dashboard ↔ engine).
//
// The LoopConsole dashboard (loop-console/dashboard/src) is the real consumer of the
// engine REST contract: the loop-console Go BFF is a TRANSPARENT reverse proxy
// (cmd/main.go `r.Route("/engine", ...)` strips the prefix and forwards), so it
// enumerates no engine paths of its own. These tests assert the engine's published
// spec (engine.yaml) covers every engine path the dashboard depends on, so a
// producer change that drops/renames a consumed route fails here BEFORE the
// dashboard breaks at runtime — the same low-coupling guarantee the cli pair gives.
//
// The list in testdata is what the dashboard consumes; keeping it in step with the
// dashboard's source is the consumer's side of the contract, in loop-console (getloopscale/loop-console#922).

const dashboardPathsFile = "testdata/dashboard-consumed-paths.txt"

func readDashboardPathList(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open(dashboardPathsFile)
	if err != nil {
		t.Fatalf("open %s: %v", dashboardPathsFile, err)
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

// isDashboardTestFixture reports whether a dashboard source file is a test/story/
// mock fixture (not production client code). Such files embed literal example URLs
// (my-app, abc) that are not real engine calls.
func isDashboardTestFixture(path string) bool {
	for _, marker := range []string{
		".test.", ".spec.", ".stories.", "/__tests__/", "/__mocks__/", "/test-utils/",
		"dev-mocks", "-mock.", ".mock.", "/mocks/",
	} {
		if strings.Contains(path, marker) {
			return true
		}
	}
	return false
}

// stripComments removes `//` line comments and `/* … */` block comments from TS/TSX
// source before the path regex runs.
//
// Without it, a line of PROSE that cites a route becomes a "call" to this guard.
// Measured 2026-08-10: `dashboard/src/main.tsx:41` documents a 2026-08-07
// measurement listing seven requests that escaped the interceptor — among them
// `/engine/api/v1/auth/whoami` — and the guard started demanding that route in the
// list of consumed paths. The dashboard calls it nowhere outside mocks and tests,
// which were already excluded per file (isDashboardTestFixture).
//
// Declaring the route in the list to silence the guard would have been worse than
// the false positive: it would assert a consumption that does not exist, and the
// contract would start lying in the direction nobody checks. A comment describing a
// bug is not the bug (B-008).
//
// The sweep is deliberately simple — it does not handle `//` inside a string
// literal, which could at most produce a false NEGATIVE on a commented-out literal
// URL. A guard that errs low is reviewable; one that errs high trains the team to
// silence it.
func stripComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))
	inBlock := false
	for _, line := range strings.Split(src, "\n") {
		for len(line) > 0 {
			if inBlock {
				end := strings.Index(line, "*/")
				if end < 0 {
					line = ""
					break
				}
				line = line[end+2:]
				inBlock = false
				continue
			}
			lineIdx := strings.Index(line, "//")
			blockIdx := strings.Index(line, "/*")
			switch {
			case blockIdx >= 0 && (lineIdx < 0 || blockIdx < lineIdx):
				out.WriteString(line[:blockIdx])
				line = line[blockIdx+2:]
				inBlock = true
			case lineIdx >= 0:
				out.WriteString(line[:lineIdx])
				line = ""
			default:
				out.WriteString(line)
				line = ""
			}
		}
		out.WriteString("\n")
	}
	return out.String()
}

// (1) every dashboard-needed engine path is present in the engine spec.
func TestDashboardConsumer_AllPathsInSpec(t *testing.T) {
	want := readDashboardPathList(t)
	spec := specPathSetNormalized(t)
	var missing []string
	for p := range want {
		if !spec[p] {
			missing = append(missing, p)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("engine.yaml is missing %d dashboard-consumed path(s): %v", len(missing), missing)
	}
}

// TestStripComments_ProseCitingARouteIsNotACall pins the B-008 false positive.
//
// The middle cases are the real one: `main.tsx` describes, in a comment, a
// measurement listing routes that escaped the interceptor. Before this cut, the
// guard read that prose as consumption and demanded the route in the declared list.
func TestStripComments_ProseCitingARouteIsNotACall(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool // must the route survive the cut?
	}{
		{"a real call", `fetch("/engine/api/v1/auth/whoami")`, true},
		{"line comment", `// escaped ("/engine/api/v1/auth/whoami")`, false},
		{"block comment", "/* see /engine/api/v1/auth/whoami */", false},
		{"multi-line block", "/*\n/engine/api/v1/auth/whoami\n*/", false},
		{"code after a block", "/* x */ fetch(\"/engine/api/v1/auth/whoami\")", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Contains(stripComments(c.src), "/engine/api/v1/auth/whoami")
			if got != c.want {
				t.Errorf("route survived=%v, want %v\nsource: %q\noutput: %q",
					got, c.want, c.src, stripComments(c.src))
			}
		})
	}
}
