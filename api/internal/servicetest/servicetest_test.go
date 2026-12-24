// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package servicetest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestChild calls the helper when this binary runs as the child of a test below, so its Fatal
// and Skip are observed from outside. Run directly, it does nothing.
func TestChild(t *testing.T) {
	if os.Getenv("SERVICETEST_CHILD") != "1" {
		return
	}
	t.Log("ADDRESS=" + Address(t, Postgres, "SERVICETEST_URL"))
}

func runChild(t *testing.T, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestChild$") //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), append([]string{"SERVICETEST_CHILD=1", ServicesEnv + "=", "SERVICETEST_URL="}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestAddressReturnsTheVariable(t *testing.T) {
	out, err := runChild(t, "SERVICETEST_URL=postgres://db")
	if err != nil || !strings.Contains(out, "ADDRESS=postgres://db") {
		t.Fatalf("err %v:\n%s", err, out)
	}
}

func TestAddressFailsWhenTheJobProvidesTheServiceAndTheVariableIsUnset(t *testing.T) {
	out, err := runChild(t, ServicesEnv+"=gitea,postgres")
	if err == nil || !strings.Contains(out, "--- FAIL: TestChild") || !strings.Contains(out, "SERVICETEST_URL is unset") {
		t.Fatalf("err %v, want a failure naming the variable:\n%s", err, out)
	}
}

func TestAddressSkipsWhenTheJobDoesNotProvideTheService(t *testing.T) {
	out, err := runChild(t, ServicesEnv+"=gitea")
	if err != nil || !strings.Contains(out, "--- SKIP: TestChild") || !strings.Contains(out, "needs postgres: set SERVICETEST_URL") {
		t.Fatalf("err %v, want a skip naming the service and the variable:\n%s", err, out)
	}
}
