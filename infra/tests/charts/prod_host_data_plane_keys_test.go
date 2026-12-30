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
	// The seeds run one after the other, each step the pinned image: the console's keys
	// first (an init container), then loopprompt's span export.
	podSpec := dig(jobs[0], "spec", "template", "spec")
	steps := append(asList(dig(podSpec, "initContainers")), asList(dig(podSpec, "containers"))...)
	var seeds [][]string
	for _, step := range steps {
		if got, _ := dig(step, "image").(string); got != want {
			t.Errorf("a seed step runs %q, want the pinned %q", got, want)
		}
		seeds = append(seeds, anyStrings(dig(step, "args")))
	}
	if want := [][]string{{"seed", "data-plane-admin-keys"}, {"seed", "loopprompt-span-export"}}; !slices.EqualFunc(seeds, want, slices.Equal) {
		t.Errorf("the seed Job runs %q, want %q in that order", seeds, want)
	}
	if got := fmt.Sprint(dig(jobs[0], "spec", "backoffLimit")); got != "0" {
		t.Errorf("the seed Job has backoffLimit %s, want 0: a refused bootstrap would only be refused again", got)
	}
}

// The seed may read and replace the Secrets of the services prod-host runs, by name, and
// no other: each service's own Secret (its bootstrap token), <service>-platform-admin and
// loopprompt-span-export, the address and key loopprompt sends its spans to looptrace with.
// It may patch two Deployments, by name: loop-console onto the keys, loopprompt onto the
// span export.
func TestProdHostSeedMayTouchTheSecretsOfItsServicesAlone(t *testing.T) {
	services := environmentStrings(t, prodHost, "dataPlane", "services")
	var keys []string
	for _, s := range services {
		keys = append(keys, s+"-platform-admin")
	}
	want := map[string][]string{
		"loop-runtime-data-plane": append(slices.Clone(services), "loopprompt-span-export"),
		"loop-runtime-system":     keys,
	}
	patched := map[string][]string{"loop-runtime-data-plane": {"loopprompt"}, "loop-runtime-system": {"loop-console"}}
	roles := prodHostSeedObjects(t, "Role")
	if len(roles) != 2 {
		t.Fatalf("data-plane-keys.yaml holds %d Roles, want one per namespace", len(roles))
	}
	for _, role := range roles {
		ns, _ := dig(role, "metadata", "namespace").(string)
		rules, _ := dig(role, "rules").([]any)
		var named, patches []string
		for _, rule := range rules {
			if slices.Contains(anyStrings(dig(rule, "resources")), "deployments") {
				if verbs := anyStrings(dig(rule, "verbs")); slices.ContainsFunc(verbs, func(v string) bool { return v != "get" }) {
					names := anyStrings(dig(rule, "resourceNames"))
					if len(names) == 0 {
						t.Errorf("%s: the seed may %v any Deployment", ns, verbs)
					}
					patches = append(patches, names...)
				}
			}
			if !slices.Contains(anyStrings(dig(rule, "resources")), "secrets") {
				continue
			}
			names := anyStrings(dig(rule, "resourceNames"))
			if verbs := anyStrings(dig(rule, "verbs")); !slices.Equal(verbs, []string{"create"}) && len(names) == 0 {
				t.Errorf("%s: the seed may %v any Secret", ns, verbs)
			}
			named = append(named, names...)
		}
		if !slices.Equal(sorted(patches), sorted(patched[ns])) {
			t.Errorf("%s: the seed may change the Deployments %q, want %q", ns, sorted(patches), sorted(patched[ns]))
		}
		if !slices.Equal(sorted(named), sorted(want[ns])) {
			t.Errorf("%s: the seed may touch the Secrets %q, want those of the services prod-host runs, %q", ns, sorted(named), sorted(want[ns]))
		}
	}
}
