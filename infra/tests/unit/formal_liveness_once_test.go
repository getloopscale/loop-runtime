// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fakeJava stands in for java: it records the arguments of each TLC run, by configuration,
// and answers as a model with no error. A check that must pass then passes, and one that
// must find a violation fails, so the script's own verdict says what each check expects.
const fakeJava = `#!/usr/bin/env bash
if [ "${1:-}" = -version ]; then echo 'openjdk version "fake"' >&2; exit 0; fi
cfg=""; prev=""
for a in "$@"; do [ "$prev" = -config ] && cfg=$a; prev=$a; done
printf '%s\t%s\n' "${cfg%.cfg}" "$*" >> "$FAKE_JAVA_LOG"
echo "Model checking completed. No error has been found."
echo "1 states generated, 1 distinct states found, 0 states left on queue."
`

var checkVerdict = regexp.MustCompile(`^(ok|FAIL) +(\S+?):? `)

// TLC's default stops every worker each time the state graph doubles to check the temporal
// properties of what it has so far, which took 214 s of the 762 s of status-version-liveness
// (run 52560377895). A check that must pass loses nothing by checking them once, on the
// complete graph (-lncheck final). A check that must find a violation keeps the default,
// where the periodic check finds it before the graph is complete. This holds every check of
// every formal script to that rule, in every profile.
func TestOnlyTheChecksThatMustPassCheckLivenessOnce(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "java"), []byte(fakeJava), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	runs := 0
	for _, script := range []string{"delivery", "runs", "sources"} {
		for _, profile := range []string{"quick", "deep"} {
			if script == "sources" && profile == "deep" {
				continue // sources/check.sh has one profile
			}
			args := filepath.Join(t.TempDir(), "args")
			cmd := exec.Command("bash", filepath.Join(repoRoot(), "formal", script, "check.sh"), profile)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_JAVA_LOG="+args)
			out, _ := cmd.CombinedOutput() // the checks that expect a violation fail against the fake

			expectsPass := map[string]bool{}
			for _, line := range strings.Split(string(out), "\n") {
				if m := checkVerdict.FindStringSubmatch(line); m != nil {
					expectsPass[m[2]] = m[1] == "ok"
				}
			}
			raw, err := os.ReadFile(args) //nolint:gosec // G304: the test's own file
			if err != nil {
				t.Fatalf("formal/%s/check.sh %s ran no TLC check: %v\n%s", script, profile, err, out)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				config, argv, _ := strings.Cut(line, "\t")
				pass, known := expectsPass[config]
				if !known {
					t.Errorf("formal/%s/check.sh %s: TLC checked %s, which the script gave no verdict for", script, profile, config)
					continue
				}
				runs++
				once := strings.Contains(" "+argv+" ", " -lncheck final ")
				simulate := strings.Contains(" "+argv+" ", " -simulate ")
				switch {
				case pass && !simulate && !once:
					t.Errorf("formal/%s/check.sh %s: %s must pass and checks liveness as the graph grows: give it -lncheck final", script, profile, config)
				case !pass && once:
					t.Errorf("formal/%s/check.sh %s: %s must find a violation and checks liveness only at the end (-lncheck final), after the whole graph", script, profile, config)
				case simulate && once:
					t.Errorf("formal/%s/check.sh %s: %s simulates and has -lncheck final, which is for an exhaustive check", script, profile, config)
				}
			}
		}
	}
	if runs == 0 {
		t.Fatal("no formal script ran a TLC check: this test checks nothing")
	}
}
