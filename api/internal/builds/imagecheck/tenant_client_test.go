// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import "testing"

// tenantECR is the registry of one tenant's session. A call for another tenant fails the
// test: every read and delete in a tenant repository goes through that tenant's session,
// which the tenant-registry role confines to the tenant's own repositories.
func tenantECR(t *testing.T, tenant string, api RegistryAPI) func(string) ECR {
	t.Helper()
	return func(asked string) ECR {
		if asked != tenant {
			t.Errorf("a registry client for tenant %q, want %q", asked, tenant)
		}
		return ECR{API: api}
	}
}
