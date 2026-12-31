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

// The deploy log printed the platform script of `task staging:platform` as one block, so the
// five minutes of a deploy could not be split among its steps (deploy log of 4249fb0,
// 2026-12-30). infra/staging/step-time.sh prints each step's name and duration, and nothing else.

func stepTime(t *testing.T, record, step string) (string, error) {
	t.Helper()
	out, err := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "step-time.sh"), record, step).CombinedOutput()
	return string(out), err
}

func TestStepTimePrintsTheDurationOfEachStepWhenTheNextStarts(t *testing.T) {
	record := filepath.Join(t.TempDir(), "steps")
	var printed []string
	for _, step := range []string{"seeds", "sync-core", "end"} {
		out, err := stepTime(t, record, step)
		if err != nil {
			t.Fatalf("step-time.sh %s: %v\n%s", step, err, out)
		}
		printed = append(printed, strings.TrimSpace(out))
	}
	if printed[0] != "" {
		t.Errorf("the first step has no step before it, but %q was printed", printed[0])
	}
	for i, step := range []string{"seeds", "sync-core"} {
		if !regexp.MustCompile(`^platform-step: ` + step + ` took \d+\.\d{3}s$`).MatchString(printed[i+1]) {
			t.Errorf("after %s, got %q", step, printed[i+1])
		}
	}
	if out, err := stepTime(t, record, "outputs"); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("end closes the last step, so the next one starts fresh, got %q (%v)", out, err)
	}
}

func TestStepTimeRefusesANameThatIsNotAStepName(t *testing.T) {
	record := filepath.Join(t.TempDir(), "steps")
	if out, err := stepTime(t, record, "sync $SECRET"); err == nil {
		t.Fatalf("a step name with a space and a variable was accepted:\n%s", out)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("a refused step wrote the record (%v)", err)
	}
}

// The platform script names each step once, starts timing at its first command and closes the
// last step after its last command.
func TestTheStagingPlatformScriptTimesItsSteps(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	start := strings.Index(text, "\n  platform:\n")
	end := strings.Index(text, "      - task: platform:verify")
	if start < 0 || end < start {
		t.Fatal("taskfiles/staging.yml has no platform task before platform:verify: the pattern is stale")
	}
	var commands []string
	for _, line := range strings.Split(text[start:end], "\n") {
		if strings.HasPrefix(line, "        ") && !strings.HasPrefix(line, "         ") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			commands = append(commands, strings.TrimSpace(line))
		}
	}
	mark := regexp.MustCompile(`^bash infra/staging/step-time\.sh "\$steps" ([a-z0-9-]+)$`)
	if len(commands) < 3 || commands[0] != "set -euo pipefail" || commands[1] != `steps="$(mktemp)"` || !mark.MatchString(commands[2]) {
		t.Fatalf("the platform script does not start timing at its first command: %q", commands[:min(3, len(commands))])
	}
	if last := commands[len(commands)-1]; last != `bash infra/staging/step-time.sh "$steps" end` {
		t.Errorf("the platform script's last command is %q, not the end of the last step", last)
	}
	seen := map[string]bool{}
	for _, c := range commands {
		if m := mark.FindStringSubmatch(c); m != nil {
			if seen[m[1]] {
				t.Errorf("the step %s is marked twice", m[1])
			}
			seen[m[1]] = true
		}
	}
	for _, step := range []string{"sync-core", "sync-build", "sync-cells", "sync-secrets", "post-core"} {
		if !seen[step] {
			t.Errorf("the platform script does not time the step %s", step)
		}
	}
}
