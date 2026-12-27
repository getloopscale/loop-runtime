// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Hermetic unit test for tenantNamespacesArgs: it builds the C10 isolation command
// without touching a cluster.

package e2e

import (
	"slices"
	"strings"
	"testing"
)

// C10 once probed the namespace "<tenant>-production", a name no deploy creates, so it
// passed whatever cell-0 held (#1429). It must select the tenant's namespaces by the
// tenant label on the cluster it checks.
func TestTenantNamespacesArgsSelectByTenantLabel(t *testing.T) {
	args := tenantNamespacesArgs("k3d-loop-runtime-cell-0", "tn-abc123")
	want := []string{"--context", "k3d-loop-runtime-cell-0", "--request-timeout=10s",
		"get", "ns", "-l", "runtime.getloopscale.com/tenant=tn-abc123", "-o", "name"}
	if !slices.Equal(args, want) {
		t.Fatalf("tenantNamespacesArgs = %q, want %q", args, want)
	}
	for _, arg := range args {
		if strings.Contains(arg, "production") {
			t.Errorf("argument %q spells an environment namespace by hand", arg)
		}
	}
}
