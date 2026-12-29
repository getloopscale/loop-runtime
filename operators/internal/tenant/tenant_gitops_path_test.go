// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"testing"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The GitOps path of a tenant is made for an environment delivered through Argo CD or a
// preview, and for nothing else: not for a team with no environment yet, nor for one whose
// environments its cell's operator delivers.
func TestATenantNeedsTheGitOpsPathOnlyForAnEnvironmentOnIt(t *testing.T) {
	gitops := loopruntimev1.TenantEnvironmentEntry{Name: "production", Project: "shop"}
	delivered := loopruntimev1.TenantEnvironmentEntry{Name: "preview", Project: "shop", Delivery: &loopruntimev1.EnvironmentDelivery{CellID: "cell-1"}}
	preview := loopruntimev1.PreviewEnvironment{Spec: loopruntimev1.PreviewEnvironmentSpec{TenantID: "tn-a"}}
	for name, c := range map[string]struct {
		envs     []loopruntimev1.TenantEnvironmentEntry
		previews []loopruntimev1.PreviewEnvironment
		want     bool
	}{
		"no environment":                    {want: false},
		"only environments of the operator": {envs: []loopruntimev1.TenantEnvironmentEntry{delivered}, want: false},
		"an environment on the GitOps path": {envs: []loopruntimev1.TenantEnvironmentEntry{delivered, gitops}, want: true},
		"a preview alone":                   {previews: []loopruntimev1.PreviewEnvironment{preview}, want: true},
	} {
		tenant := &loopruntimev1.Tenant{Spec: loopruntimev1.TenantSpec{Environments: c.envs}}
		if got := hasGitOpsEnvironment(tenant, c.previews); got != c.want {
			t.Errorf("%s: needs the GitOps path %v, want %v", name, got, c.want)
		}
	}
}
