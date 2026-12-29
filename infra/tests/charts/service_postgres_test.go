// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// In production each data-plane service has a PostgreSQL cluster of its own
// (docs/decisions/2026-12-01-data-plane-postgres-clusters.md): a service that saturates its
// instance slows no other, and its data is restored without restoring theirs. preprod runs
// what production does, and loopskills is the first service there.
func TestPreprod_LoopskillsHasAPostgresClusterOfItsOwn(t *testing.T) {
	const release = "loopskills-postgres"
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", release,
		"infra/helm/platform-postgres", preprodOutputs...)

	databases := renderedObjectsOfKind(t, rendered, "Database")
	if len(databases) != 1 || dig(databases[0], "spec", "name") != "loopskills" {
		t.Fatalf("%s holds %d databases, want loopskills alone", release, len(databases))
	}
	cluster := renderedObject(t, rendered, "Cluster", release)
	if cluster == nil {
		t.Fatalf("no Cluster %s", release)
	}
	if got := dig(cluster, "spec", "instances"); got != 3 {
		t.Errorf("instances = %v, want 3", got)
	}
	if got := dig(cluster, "spec", "postgresql", "synchronous", "dataDurability"); got != "required" {
		t.Errorf("synchronous.dataDurability = %v, want required", got)
	}
	plugins, _ := dig(cluster, "spec", "plugins").([]any)
	if len(plugins) != 1 || dig(plugins[0].(map[string]any), "parameters", "serverName") != release {
		t.Errorf("plugins = %v, want an archive under the name %s, apart from the shared cluster's", plugins, release)
	}
	if renderedObject(t, rendered, "ScheduledBackup", release) == nil {
		t.Errorf("no ScheduledBackup %s", release)
	}

	shared := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "platform-postgres",
		"infra/helm/platform-postgres", preprodOutputs...)
	if strings.Contains(shared, "loopskills") {
		t.Error("the shared cluster still holds something of loopskills")
	}

	service := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loopskills",
		"infra/helm/data-plane-service", preprodOutputs...)
	if !strings.Contains(service, "@"+release+"-rw.loop-runtime-data-plane.svc.cluster.local:5432/loopskills") {
		t.Errorf("loopskills does not connect to %s", release)
	}
	for _, name := range []string{"platform-postgres-rw", "platform-postgres-ca"} {
		if strings.Contains(service, name) {
			t.Errorf("loopskills still uses %s, of the shared cluster", name)
		}
	}
}

func TestTheVolumeAlertCoversEveryPostgresClusterOfTheDataPlane(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), platformPostgresRulesFile))
	if err != nil {
		t.Fatal(err)
	}
	selectors := regexp.MustCompile(`persistentvolumeclaim=~"([^"]+)"`).FindAllStringSubmatch(string(raw), -1)
	if len(selectors) == 0 {
		t.Fatal("no alert reads the volumes of the clusters")
	}
	for _, s := range selectors {
		for _, claim := range []string{"platform-postgres-1", "loopskills-postgres-1-wal"} {
			if !regexp.MustCompile(`^(?:` + s[1] + `)$`).MatchString(claim) {
				t.Errorf("the selector %q does not cover the volume %s", s[1], claim)
			}
		}
	}
}
