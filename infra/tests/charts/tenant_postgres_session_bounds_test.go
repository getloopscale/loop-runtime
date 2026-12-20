// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// A customer's session on a tenant cluster is bounded where the customer cannot lift the
// bound (getloopscale/loop-runtime#680): PgBouncer cancels a query past query_timeout and
// closes a transaction left idle past idle_transaction_timeout, whatever the session SETs,
// and temp_file_limit, which only a superuser may change, caps the temporary files one
// process writes. Every environment that installs a tenant cluster gets them from the
// helmfile, so none can leave them out by omission.
func TestTenantPostgresBoundsEveryCustomerSession(t *testing.T) {
	envs := map[string][]string{
		"staging": helmfileCoreEnv,
		"preprod": preprodOutputs,
	}
	for env, extra := range envs {
		t.Run(env, func(t *testing.T) {
			out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "tenant-postgres-1",
				"infra/helm/platform-postgres", extra...)

			pooler := renderedObject(t, out, "Pooler", "tenant-postgres-1-pooler")
			if pooler == nil {
				t.Fatal("the release renders no Pooler")
			}
			for name, want := range map[string]string{
				"query_timeout":            "300",
				"idle_transaction_timeout": "60",
			} {
				if got, _ := dig(pooler, "spec", "pgbouncer", "parameters", name).(string); got != want {
					t.Errorf("pooler %s = %q, want %q", name, got, want)
				}
			}

			clusters := renderedObjectsOfKind(t, out, "Cluster")
			if len(clusters) != 1 {
				t.Fatalf("the release renders %d Clusters, want 1", len(clusters))
			}
			if got, _ := dig(clusters[0], "spec", "postgresql", "parameters", "temp_file_limit").(string); got != "1GB" {
				t.Errorf("temp_file_limit = %q, want 1GB", got)
			}
		})
	}
}
