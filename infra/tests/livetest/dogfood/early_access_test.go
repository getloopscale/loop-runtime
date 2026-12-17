// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A journey that signs up grants the address first, on the core context the validation
// names, with infra/staging/grant-early-access.sh (getloopscale/loop-console#844).
func TestGrantEarlyAccessRunsTheScriptOnTheCoreContext(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	stub := "#!/bin/bash\necho \"$*\" >>" + calls + "\n"
	if err := os.WriteFile(filepath.Join(bin, "bash"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv(CoreContextEnv, "core")
	if err := GrantEarlyAccess(context.Background(), "delivered+team-1@resend.dev"); err != nil {
		t.Fatalf("GrantEarlyAccess: %v", err)
	}
	data, _ := os.ReadFile(calls)
	if !strings.Contains(string(data), "infra/staging/grant-early-access.sh core delivered+team-1@resend.dev") {
		t.Errorf("GrantEarlyAccess did not run the script on the core context:\n%s", data)
	}
}

func TestGrantEarlyAccessNeedsTheCoreContext(t *testing.T) {
	t.Setenv(CoreContextEnv, "")
	err := GrantEarlyAccess(context.Background(), "a@b.c")
	if err == nil || !strings.Contains(err.Error(), CoreContextEnv) {
		t.Fatalf("GrantEarlyAccess without %s must fail and name it, got %v", CoreContextEnv, err)
	}
}
