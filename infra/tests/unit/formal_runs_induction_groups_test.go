// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// formal/runs/induction.sh runs the checks of one group of induction-checks.txt. A value of
// FORMAL_GROUP that names no group exactly must stop the script before it runs anything:
// otherwise the loop selects no line and the script reports success with nothing checked.

func TestInductionRefusesAGroupItDoesNotList(t *testing.T) {
	// An empty archive fails its SHA-256 check, so a group the script wrongly accepted ends with
	// exit 1 there, never with a download or a run of Apalache.
	archive := filepath.Join(t.TempDir(), "apalache.tgz")
	if err := os.WriteFile(archive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{
		"runs-induction runs-induction-mutants-1",
		"runs-induction-mutants-3 ",
		" runs-induction",
		"runs-induction-mutants",
		"runs-induction-mutants-4",
		"runs-induction\nruns-induction-mutants-9",
	} {
		t.Run(group, func(t *testing.T) {
			cmd := exec.Command("bash", filepath.Join(repoRoot(), "formal", "runs", "induction.sh"), "quick")
			cmd.Env = append(os.Environ(), "FORMAL_GROUP="+group, "APALACHE_ARCHIVE="+archive,
				"FORMAL_LOG_DIR="+t.TempDir())
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "is none of") {
				t.Fatalf("FORMAL_GROUP=%q: err = %v, want exit 2 naming the groups:\n%s", group, err, out)
			}
		})
	}
}
