// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A cluster of customer databases archives its WAL and takes base backups like the
// platform's, to the bucket and as the role infra-live declares for customer data
// (storage/s3 tenant-postgres-backups, identity/core-tenant-postgres), apart from the
// platform's bucket and role. Without them, losing the volume loses every database on it.
func TestStaging_TenantPostgresBacksUpToTheCustomerBucketAsItsRole(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "tenant-postgres-1",
		"infra/helm/platform-postgres", helmfileCoreEnv...)

	store := renderedObject(t, out, "ObjectStore", "tenant-postgres-1")
	if store == nil {
		t.Fatal("staging renders no ObjectStore for tenant-postgres-1")
	}
	if got := dig(store, "spec", "configuration", "destinationPath"); got != "s3://loop-runtime-staging-tenant-postgres-backups-000000000000/" {
		t.Errorf("destinationPath = %v, want the tenant-postgres-backups bucket", got)
	}
	cluster := renderedObject(t, out, "Cluster", "tenant-postgres-1")
	if cluster == nil {
		t.Fatal("staging renders no Cluster tenant-postgres-1")
	}
	role := dig(cluster, "spec", "serviceAccountTemplate", "metadata", "annotations", "eks.amazonaws.com/role-arn")
	if role != "arn:aws:iam::000000000000:role/loop-runtime-staging-core-tenant-postgres" {
		t.Errorf("the instances assume %v, want loop-runtime-staging-core-tenant-postgres", role)
	}
	if renderedObject(t, out, "ScheduledBackup", "tenant-postgres-1") == nil {
		t.Error("staging renders no ScheduledBackup for tenant-postgres-1")
	}
}

// The plugin that archives has to be installed before a cluster that names it, or the
// operator refuses the cluster on a fresh environment.
func TestStaging_TenantPostgresIsInstalledAfterTheBarmanCloudPlugin(t *testing.T) {
	out := helmfileRun(t, append(append([]string{}, helmfileCoreEnv...), stagingOutputs...),
		"-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", "staging", "--state-values-set", "chartMirror=", "build")

	var state struct {
		Releases []struct {
			Name  string   `json:"name"`
			Needs []string `json:"needs"`
		} `json:"releases"`
	}
	for _, doc := range strings.Split(out, "\n---") {
		if !strings.Contains(doc, "releases:") {
			continue
		}
		if err := yaml.Unmarshal([]byte(doc), &state); err != nil {
			t.Fatalf("decode helmfile build output: %v\n%s", err, truncate(doc, 500))
		}
	}
	for _, release := range state.Releases {
		if release.Name != "tenant-postgres-1" {
			continue
		}
		// helmfile build prefixes a need with the release's kube context.
		if !slices.ContainsFunc(release.Needs, func(need string) bool {
			return strings.HasSuffix(need, "cnpg-system/plugin-barman-cloud")
		}) {
			t.Errorf("tenant-postgres-1 needs %v, want cnpg-system/plugin-barman-cloud among them", release.Needs)
		}
		return
	}
	t.Fatal("helmfile build lists no tenant-postgres-1 release")
}
