// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// The databases customers create for their own applications live in PostgreSQL clusters
// of their own, apart from the platform's: a customer writes the SQL that runs there, so
// its load and its failures must not reach the platform's data. Staging runs one.

func TestStaging_RunsATenantPostgresApartFromThePlatforms(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "tenant-postgres-1",
		"infra/helm/platform-postgres", helmfileCoreEnv...)

	clusters := renderedObjectsOfKind(t, out, "Cluster")
	if len(clusters) != 1 {
		t.Fatalf("the release renders %d Clusters, want 1", len(clusters))
	}
	cluster := clusters[0]
	if got := dig(cluster, "metadata", "name"); got != "tenant-postgres-1" {
		t.Errorf("Cluster name = %v, want tenant-postgres-1", got)
	}
	platform := dig(renderedObjectsOfKind(t, helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging",
		"platform-postgres", "infra/helm/platform-postgres", helmfileCoreEnv...), "Cluster")[0], "spec", "imageName")
	if got := dig(cluster, "spec", "imageName"); got != platform {
		t.Errorf("tenant cluster image = %v, want the platform cluster's %v", got, platform)
	}
	row := releaseInEnvironment(t, "staging", "tenant-postgres-1")
	if row.Namespace != "loop-runtime-tenant-databases" {
		t.Errorf("release namespace = %q, want loop-runtime-tenant-databases", row.Namespace)
	}
	if !row.Installed {
		t.Error("staging does not install tenant-postgres-1")
	}
}

// Customer databases are created by the platform's API at run time, one per account, and
// not listed in the environment: a release that declared them would be the second writer.
func TestStaging_TenantPostgresDeclaresNoDatabase(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "tenant-postgres-1",
		"infra/helm/platform-postgres", helmfileCoreEnv...)
	if dbs := renderedObjectsOfKind(t, out, "Database"); len(dbs) != 0 {
		t.Errorf("the release declares %d Databases, want none", len(dbs))
	}
}

// Every connection to a customer database goes through the pooler, which caps the server
// connections one database may hold: without the cap one customer could take them all.
func TestStaging_TenantPostgresIsReachedThroughAPoolerThatCapsEachDatabase(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "tenant-postgres-1",
		"infra/helm/platform-postgres", helmfileCoreEnv...)
	pooler := renderedObject(t, out, "Pooler", "tenant-postgres-1-pooler")
	if pooler == nil {
		t.Fatal("the release renders no Pooler")
	}
	if got, _ := dig(pooler, "spec", "pgbouncer", "parameters", "max_db_connections").(string); got == "" || got == "0" {
		t.Errorf("max_db_connections = %q, want a cap per database", got)
	}
	policy := renderedObject(t, out, "NetworkPolicy", "tenant-postgres-1")
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		for _, peer := range asSlice(dig(rule, "from")) {
			if dig(peer, "podSelector", "matchLabels", "app.kubernetes.io/part-of") != nil {
				t.Errorf("the tenant cluster admits the platform's data-plane services directly: %v", peer)
			}
		}
	}
	if !policyAdmits(policy, "cnpg.io/poolerName", "tenant-postgres-1-pooler", 5432) {
		t.Error("the tenant cluster does not admit its pooler")
	}
}

func TestOtherEnvironments_InstallNoTenantPostgres(t *testing.T) {
	for _, env := range []string{"dev", "dev-public", "prod", "standalone"} {
		out := helmfileRun(t, helmfileCoreEnv,
			"-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", env, "list", "--output=json")
		if strings.Contains(out, `"name":"tenant-postgres-`) {
			t.Errorf("%s lists a tenant-postgres release; only staging declares one", env)
		}
	}
}
