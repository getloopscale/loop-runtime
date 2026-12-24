// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// The account inventory that proves a preprod destroy left nothing behind is Python, since it
// reads AWS with boto3. Its own tests stand in clients for boto3 and need no AWS.
func TestPreprodInventoryFindsWhatTheRunLeftAndWhatTheDestroyRemoved(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatal("python3 is not on PATH; the inventory and its tests need it")
	}
	cmd := exec.Command("python3", "-I", filepath.Join(repoRoot(), "infra", "preprod", "inventory_test.py"), "-v")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the inventory's tests failed: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
