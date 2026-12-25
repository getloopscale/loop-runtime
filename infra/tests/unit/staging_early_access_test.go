// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The console admits a new account only for an address on its early access list
// (getloopscale/loop-console#844). The validation creates accounts, so it grants each address
// before the account is made, with the console's own command, as an operator grants a wave.

func earlyAccessHash(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:])
}

func TestGrantEarlyAccessGrantsEachNormalizedAddressWithTheConsoleCommand(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeStub(t, bin, "kubectl", `echo "kubectl $*" >>"`+calls+`"; echo "--- stdin" >>"`+calls+`"; cat >>"`+calls+`"`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/grant-early-access.sh"), "core", "a-wave", " Delivered+Team-1@Resend.dev ", "validate@getloopscale.com")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("grant-early-access.sh: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	got := string(data)
	want := "kubectl --context core -n loop-runtime-system exec -i deploy/loop-console -- /cloud-api grant-early-access a-wave -"
	if !strings.Contains(got, want) {
		t.Errorf("the grant does not run %q:\n%s", want, got)
	}
	for _, email := range []string{"delivered+team-1@resend.dev", "validate@getloopscale.com"} {
		if !strings.Contains(got, earlyAccessHash(email)) {
			t.Errorf("the grant does not send the hash of %s:\n%s", email, got)
		}
	}
	if strings.Contains(strings.ToLower(got), "resend.dev") {
		t.Errorf("an address reached kubectl in the clear:\n%s", got)
	}
}

func TestGrantEarlyAccessFailsWhenTheConsoleRefuses(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `cat >/dev/null; echo "refused" >&2; exit 1`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/grant-early-access.sh"), "core", "validate", "a@b.c")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a refused grant must fail the script:\n%s", out)
	}
}

// The wave is the second argument, checked as the console's CHECK checks it before anything
// reaches the cluster; a missing wave is a usage error, not an address.
func TestGrantEarlyAccessRefusesAWaveTheConsoleWouldRefuse(t *testing.T) {
	for _, args := range [][]string{
		{"core", "Bad_Wave", "a@b.c"},
		{"core", "-leading-dash", "a@b.c"},
		{"core", "a@b.c"},
		{"core", "validate"},
	} {
		bin := t.TempDir()
		calls := filepath.Join(bin, "calls")
		writeStub(t, bin, "kubectl", `echo "kubectl $*" >>"`+calls+`"; cat >/dev/null`)
		cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/grant-early-access.sh")}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%v: the script must refuse it:\n%s", args, out)
		}
		if _, statErr := os.Stat(calls); statErr == nil {
			t.Errorf("%v: kubectl ran before the arguments were checked", args)
		}
	}
}

// Every identity the validation seeds is granted before it is seeded: after the 06:00 rebuild
// none of them has a team, and the console refuses the token exchange of an address it was
// not granted.
func TestStagingValidateGrantsTheSeededIdentitiesBeforeSeedingThem(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	start := strings.Index(script, "seed_token() {")
	end := strings.Index(script[start:], "\n}\n")
	if start < 0 || end < 0 {
		t.Fatal("no seed_token in infra/validate/validate.sh")
	}
	body := script[start : start+end]
	grant := strings.Index(body, "grant-early-access.sh")
	seed := strings.Index(body, "seed_identity \"$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL\"")
	if grant < 0 || seed < 0 || grant > seed {
		t.Fatalf("seed_token does not grant early access before it seeds the first identity")
	}
	for _, want := range []string{"$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL", "$LOOP_RUNTIME_DOGFOOD_PEER_EMAIL", "$LOOP_RUNTIME_DOGFOOD_IDENTITY_EMAIL", "$IDENTITY-$name@getloopscale.com"} {
		if !strings.Contains(body[:grant], want) {
			t.Errorf("seed_token does not grant %s before it seeds", want)
		}
	}
}

// The screen pass registers delivered+screens-<run>@resend.dev: validate.sh picks the run,
// grants that address and hands the run to the pass.
func TestStagingValidateGrantsTheScreenPassRegistration(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	start := strings.Index(script, "run_screens() {")
	end := strings.Index(script[start:], "\n}\n")
	body := script[start : start+end]
	for _, want := range []string{"grant-early-access.sh", "delivered+screens-$run@resend.dev", "-e SCREENS_RUN=\"$run\""} {
		if !strings.Contains(body, want) {
			t.Errorf("run_screens lacks %s", want)
		}
	}
	// The global setup keeps the run validate.sh gives and hands it to every worker.
	setup, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/global-setup.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/screens.spec.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(setup), "process.env.SCREENS_RUN ||=") || !strings.Contains(string(spec), "required('SCREENS_RUN')") {
		t.Error("the screen pass does not take its run from SCREENS_RUN, so the granted address is not the one it registers")
	}
}
