// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// infra/prod-host/data-plane-keys.yaml is the Job `prod-host.sh data-plane-keys` runs: the
// seed that gives loop-console the key of every data-plane service prod-host runs.

func prodHostSeedObjects(t *testing.T, kind string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "prod-host", "data-plane-keys.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return renderedObjectsOfKind(t, string(raw), kind)
}

// The seed runs the loopruntime-ops build environments/prod-host.yaml pins, by digest, so
// the image the Job runs is the one the environment names and nothing a tag can move.
func TestProdHostSeedRunsThePinnedImage(t *testing.T) {
	env := environmentFile(t, prodHost)
	registry, _ := dig(env, "platformImages", "registry").(string)
	tag, _ := dig(env, "platformImages", "tags", "loopruntime-ops").(string)
	if tag == "" {
		t.Fatal("environments/prod-host.yaml pins no loopruntime-ops")
	}
	want := registry + "loopruntime-ops:" + tag
	jobs := prodHostSeedObjects(t, "Job")
	if len(jobs) != 1 {
		t.Fatalf("data-plane-keys.yaml holds %d Jobs, want 1", len(jobs))
	}
	containers, _ := dig(jobs[0], "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("the seed Job runs %d containers, want 1", len(containers))
	}
	if got, _ := dig(containers[0], "image").(string); got != want {
		t.Errorf("the seed Job runs %q, want the pinned %q", got, want)
	}
	if got := anyStrings(dig(containers[0], "args")); !slices.Equal(got, []string{"seed", "data-plane-admin-keys"}) {
		t.Errorf("the seed Job runs %q, want seed data-plane-admin-keys", got)
	}
	if got := fmt.Sprint(dig(jobs[0], "spec", "backoffLimit")); got != "0" {
		t.Errorf("the seed Job has backoffLimit %s, want 0: a refused bootstrap would only be refused again", got)
	}
}

// The seed may read and replace the Secrets of the services prod-host runs, by name, and
// no other: each service's own Secret (its bootstrap token) and <service>-platform-admin.
func TestProdHostSeedMayTouchTheSecretsOfItsServicesAlone(t *testing.T) {
	services := environmentStrings(t, prodHost, "dataPlane", "services")
	var keys []string
	for _, s := range services {
		keys = append(keys, s+"-platform-admin")
	}
	want := map[string][]string{
		"loop-runtime-data-plane": services,
		"loop-runtime-system":     keys,
	}
	roles := prodHostSeedObjects(t, "Role")
	if len(roles) != 2 {
		t.Fatalf("data-plane-keys.yaml holds %d Roles, want one per namespace", len(roles))
	}
	for _, role := range roles {
		ns, _ := dig(role, "metadata", "namespace").(string)
		rules, _ := dig(role, "rules").([]any)
		var named []string
		for _, rule := range rules {
			if !slices.Contains(anyStrings(dig(rule, "resources")), "secrets") {
				continue
			}
			names := anyStrings(dig(rule, "resourceNames"))
			if verbs := anyStrings(dig(rule, "verbs")); !slices.Equal(verbs, []string{"create"}) && len(names) == 0 {
				t.Errorf("%s: the seed may %v any Secret", ns, verbs)
			}
			named = append(named, names...)
		}
		if !slices.Equal(sorted(named), sorted(want[ns])) {
			t.Errorf("%s: the seed may touch the Secrets %q, want those of the services prod-host runs, %q", ns, sorted(named), sorted(want[ns]))
		}
	}
}
