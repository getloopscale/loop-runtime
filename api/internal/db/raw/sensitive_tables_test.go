// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package raw

import "testing"

func TestSensitiveTables_PopulatedWithCanonicalEntries(t *testing.T) {
	// The list MUST contain the canonical sensitive tables: the 9 of ADR-1 §6 D5 and
	// secret_version_entries, which holds the ciphertext of every secret version (000114).
	want := []string{
		"secrets",
		"secret_version_entries",
		"audit_log",
		"users",
		"tenants",
		"tenant_members",
		"subscriptions",
		"tenants_pending_deletion",
		"tenant_tombstones",
		"cells",
	}
	if len(SensitiveTables) != len(want) {
		t.Fatalf("SensitiveTables length: want %d got %d", len(want), len(SensitiveTables))
	}
	for i, w := range want {
		if SensitiveTables[i] != w {
			t.Errorf("SensitiveTables[%d]: want %q got %q", i, w, SensitiveTables[i])
		}
	}
}
