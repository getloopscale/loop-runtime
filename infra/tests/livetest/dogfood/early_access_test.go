// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubCommand puts an executable named name first on PATH, which appends its arguments to
// the returned file and prints out.
func stubCommand(t *testing.T, name, out string) string {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	stub := "#!/bin/sh\necho \"$*\" >>" + calls + "\nprintf '%s' '" + out + "'\n"
	if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return calls
}

// A journey that signs up grants the address first, in the wave it names, on the core
// context the validation names, with infra/staging/grant-early-access.sh
// (getloopscale/loop-console#844).
func TestGrantEarlyAccessRunsTheScriptOnTheCoreContextInTheWave(t *testing.T) {
	calls := stubCommand(t, "bash", "")
	t.Setenv(CoreContextEnv, "core")
	if err := GrantEarlyAccess(context.Background(), "a-wave", "delivered+team-1@resend.dev"); err != nil {
		t.Fatalf("GrantEarlyAccess: %v", err)
	}
	data, _ := os.ReadFile(calls)
	if !strings.Contains(string(data), "../../../staging/grant-early-access.sh core a-wave delivered+team-1@resend.dev") {
		t.Errorf("GrantEarlyAccess did not run the script on the core context with the wave:\n%s", data)
	}
	// The suite runs from its package's directory, where that path is infra/staging's script.
	if _, err := os.Stat("../../../staging/grant-early-access.sh"); err != nil {
		t.Errorf("the script is not where GrantEarlyAccess runs it: %v", err)
	}
}

func TestGrantEarlyAccessNeedsTheCoreContext(t *testing.T) {
	t.Setenv(CoreContextEnv, "")
	err := GrantEarlyAccess(context.Background(), ValidationWave, "a@b.c")
	if err == nil || !strings.Contains(err.Error(), CoreContextEnv) {
		t.Fatalf("GrantEarlyAccess without %s must fail and name it, got %v", CoreContextEnv, err)
	}
}

// The first wave is the console's own setting, read from its ConfigMap on the core context.
func TestFirstWaveReadsTheConsoleSetting(t *testing.T) {
	calls := stubCommand(t, "kubectl", "a-first-wave")
	t.Setenv(CoreContextEnv, "core")
	wave, err := FirstWave(context.Background())
	if err != nil || wave != "a-first-wave" {
		t.Fatalf("FirstWave = %q, %v; want a-first-wave", wave, err)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{"--context core", "-n loop-runtime-system", "configmap loop-console", "{.data.EARLY_ACCESS_FIRST_WAVE}"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("kubectl was not called with %q:\n%s", want, data)
		}
	}
}

// A console with no first wave has nothing to prove: the journey fails and says so.
func TestFirstWaveFailsWhenTheConsoleHasNone(t *testing.T) {
	stubCommand(t, "kubectl", "")
	t.Setenv(CoreContextEnv, "core")
	if _, err := FirstWave(context.Background()); err == nil || !strings.Contains(err.Error(), "EARLY_ACCESS_FIRST_WAVE") {
		t.Fatalf("FirstWave with no setting must fail and name it, got %v", err)
	}
}

// VerifyAddress marks the identity's address verified through the admin API, as following
// the verification mail would: the journey's sink address never delivers that mail.
func TestVerifyAddressPatchesTheVerifiableAddress(t *testing.T) {
	var method, path string
	var patch []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &patch)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	if err := VerifyAddress(context.Background(), server.Client(), server.URL, "id-1"); err != nil {
		t.Fatalf("VerifyAddress: %v", err)
	}
	if method != http.MethodPatch || path != "/admin/identities/id-1" {
		t.Errorf("request = %s %s", method, path)
	}
	want := map[string]any{"/verifiable_addresses/0/verified": true, "/verifiable_addresses/0/status": "completed"}
	if len(patch) != len(want) {
		t.Fatalf("patch = %v; want %v", patch, want)
	}
	for _, op := range patch {
		p, _ := op["path"].(string)
		if op["op"] != "replace" || op["value"] != want[p] {
			t.Errorf("operation %v; want replace %s with %v", op, p, want[p])
		}
	}
}

func TestVerifyAddressFailsOnARefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	if err := VerifyAddress(context.Background(), server.Client(), server.URL, "id-1"); err == nil {
		t.Fatal("VerifyAddress must fail when Kratos refuses the patch")
	}
}
