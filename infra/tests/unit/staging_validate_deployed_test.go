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

// infra/staging/validate-deployed.sh is what loop-runtime-staging-validate.service runs: it
// validates the commit the last successful deploy handed over in validate-next (#1123).

type validateDeployedRun struct {
	out       string
	err       error
	validated string
	state     string
	// rerun is what the run asked to rerun alone, one commit per line (failed-spec-rerun.sh).
	rerun string
}

// validateDeployed runs validate-deployed.sh with a checkout at a commit of its own and, when
// handed is not empty, that commit (or handed itself) in validate-next.
func validateDeployed(t *testing.T, handed string, validateExit string) validateDeployedRun {
	t.Helper()
	state := t.TempDir()
	checkout := filepath.Join(state, "checkout")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, checkout, "git", "init", "--quiet")
	run(t, checkout, "git", "commit", "--quiet", "--allow-empty", "-m", "deployed")
	head := run(t, checkout, "git", "rev-parse", "HEAD")
	switch handed {
	case "":
	case "head":
		handed = head
	}
	if handed != "" {
		if err := os.WriteFile(filepath.Join(state, "validate-next"), []byte(handed+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	validated := filepath.Join(t.TempDir(), "validated")
	validate := filepath.Join(t.TempDir(), "validate")
	if err := os.WriteFile(validate, []byte("#!/usr/bin/env bash\necho \"$1\" >> "+validated+"\nexit "+validateExit+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/validate-deployed.sh"))
	reruns := filepath.Join(t.TempDir(), "reruns")
	rerun := filepath.Join(t.TempDir(), "rerun")
	if err := os.WriteFile(rerun, []byte("#!/usr/bin/env bash\necho \"$*\" >> "+reruns+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "DEPLOY_STATE_DIR="+state, "DEPLOY_VALIDATE_RUN_CMD="+validate, "DEPLOY_RERUN_CMD="+rerun)
	out, err := cmd.CombinedOutput()
	return validateDeployedRun{out: string(out), err: err, validated: strings.TrimSpace(readOrEmpty(validated)), state: state,
		rerun: strings.TrimSpace(readOrEmpty(reruns))}
}

func TestValidateDeployedValidatesTheHandedCommitOnce(t *testing.T) {
	r := validateDeployed(t, "head", "0")
	if r.err != nil {
		t.Fatalf("validate-deployed.sh failed: %v\n%s", r.err, r.out)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(r.validated) {
		t.Errorf("validated %q, want the handed commit", r.validated)
	}
	if _, err := os.Stat(filepath.Join(r.state, "validate-next")); !os.IsNotExist(err) {
		t.Errorf("the handed commit is still waiting, and would be validated again: %v", err)
	}
}

func TestValidateDeployedFailsWithTheValidation(t *testing.T) {
	r := validateDeployed(t, "head", "1")
	if r.err == nil {
		t.Fatalf("a failed validation exited 0:\n%s", r.out)
	}
	if _, err := os.Stat(filepath.Join(r.state, "validate-next")); !os.IsNotExist(err) {
		t.Errorf("a failed validation is retried: the commit still waits: %v", err)
	}
}

// The checkout moved after the handover (a rebuild took the lock first): validating would test
// another deployment than the one handed over.
func TestValidateDeployedRefusesACheckoutThatMovedOn(t *testing.T) {
	other := strings.Repeat("a", 40)
	r := validateDeployed(t, other, "0")
	if r.err == nil {
		t.Fatalf("a checkout at another commit was validated:\n%s", r.out)
	}
	if r.validated != "" {
		t.Errorf("validated %q", r.validated)
	}
	if !strings.Contains(r.out, other) || !strings.Contains(r.out, "not validated") {
		t.Errorf("the refusal does not name the commit it did not validate:\n%s", r.out)
	}
}

func TestValidateDeployedDoesNothingWithoutAHandedCommit(t *testing.T) {
	r := validateDeployed(t, "", "1")
	if r.err != nil || r.validated != "" {
		t.Errorf("with no commit handed over: %v, validated %q\n%s", r.err, r.validated, r.out)
	}
}

// The validation holds the lock the deploy and the rebuild take, so the platform never changes
// under a running round.
func TestTheValidateUnitHoldsThePlatformLock(t *testing.T) {
	deploy := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-staging-deploy.service")
	validate := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-staging-validate.service")
	lock := regexp.MustCompile(`flock [^/]*(/run/\S+\.lock)`)
	d, v := lock.FindStringSubmatch(deploy), lock.FindStringSubmatch(validate)
	if d == nil || v == nil || d[1] != v[1] {
		t.Fatalf("the validation unit does not take the deploy's lock: deploy %v, validate %v", d, v)
	}
	if !regexp.MustCompile(`(?m)^ExecStart=/usr/bin/flock .*/usr/local/lib/loop-runtime-staging/validate-deployed\.sh$`).MatchString(validate) {
		t.Errorf("the validation unit does not run the installed validate-deployed.sh:\n%s", validate)
	}
	if strings.Contains(readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-staging-deploy.timer"), "validate") {
		t.Errorf("a timer starts the validation")
	}
}

// A red round starts the diagnostic rerun of its failed specs alone (failed-spec-rerun.sh), outside
// the validate unit, so the lock is free for it; a green round and a round stopped from outside,
// which reports exit 143, start none.
func TestValidateDeployedStartsTheRerunOfTheFailedSpecsOfARedRoundOnly(t *testing.T) {
	red := validateDeployed(t, "head", "1")
	if red.rerun != red.validated || red.rerun == "" {
		t.Errorf("a red round asked to rerun %q, want the validated commit %q:\n%s", red.rerun, red.validated, red.out)
	}
	for _, exit := range []string{"0", "143"} {
		if r := validateDeployed(t, "head", exit); r.rerun != "" {
			t.Errorf("a round that exited %s asked to rerun %q", exit, r.rerun)
		}
	}
}
