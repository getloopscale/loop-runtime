// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// loopskills, the catalog of skills an agent retrieves at run time, runs on staging as the
// other data-plane services do: its database on platform-postgres (with pgvector), its Secrets
// from the platform secret, and loop-console given its address and platform key.
func renderStagingLoopskills(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopskills",
		"infra/helm/data-plane-service", stagingOutputs...)
}

func TestStaging_RunsLoopskillsOnThePlatformPostgres(t *testing.T) {
	if !releaseInEnvironment(t, "staging", "loopskills").Installed {
		t.Fatal("staging does not install the loopskills release")
	}
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	db := renderedObject(t, database, "Database", "platform-postgres-loopskills")
	if db == nil {
		t.Fatal("platform-postgres renders no Database for loopskills")
	}
	if got := dig(db, "spec", "owner"); got != "loopskills" {
		t.Errorf("the loopskills database is owned by %v, want loopskills", got)
	}
	var declared []string
	extensions, _ := dig(db, "spec", "extensions").([]any)
	for _, e := range extensions {
		name, _ := dig(e.(map[string]any), "name").(string)
		declared = append(declared, name)
	}
	if strings.Join(declared, ",") != "vector" {
		t.Errorf("the loopskills database declares %v, want [vector] (migration 0004)", declared)
	}
	if renderedObject(t, renderStagingLoopskills(t), "ExternalSecret", "loopskills-postgres-role") == nil {
		t.Error("the loopskills release does not write the Secret its database role reads")
	}
}

func TestStaging_LoopskillsRunsThePublishedImageWithAuthRequired(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopskills(t), "Deployment", "loopskills")
	if deployment == nil {
		t.Fatal("the loopskills release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	image, _ := dig(container, "image").(string)
	if !regexp.MustCompile(`^ghcr\.io/getloopscale/loopskills:develop-[0-9a-f]{7}$`).MatchString(image) {
		t.Errorf("loopskills runs %q, want ghcr.io/getloopscale/loopskills at a develop build", image)
	}
	if got := dig(deployment, "spec", "template", "spec", "securityContext", "runAsUser"); got != 1000 {
		t.Errorf("loopskills runs as uid %v, want the image's node user 1000", got)
	}
	env := map[string]any{}
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)] = m["value"]
	}
	if env["LOOPSKILLS_AUTH_REQUIRED"] != "true" {
		t.Errorf("LOOPSKILLS_AUTH_REQUIRED = %v, want true", env["LOOPSKILLS_AUTH_REQUIRED"])
	}
	names := containerEnvNames(t, deployment)
	for _, name := range []string{"LOOPSKILLS_PG_URI", "LOOPSKILLS_PLATFORM_ADMIN_KEY"} {
		if !names[name] {
			t.Errorf("loopskills is not given %s", name)
		}
	}
	// Without a provider key it embeds deterministically, so staging spends nothing.
	if names["OPENAI_API_KEY"] {
		t.Error("loopskills is given OPENAI_API_KEY on staging")
	}
}

func TestStaging_LoopConsoleReadsTheLoopskillsKeySecret(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console",
		"charts/loop-console", stagingOutputs...)
	deployment := renderedObject(t, rendered, "Deployment", "loop-console")
	if deployment == nil {
		t.Fatal("the loop-console release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	sources, _ := dig(container, "envFrom").([]any)
	for _, s := range sources {
		if dig(s.(map[string]any), "secretRef", "name") == "loopskills-platform-admin" {
			return
		}
	}
	t.Errorf("loop-console envFrom = %v, want the Secret loopskills-platform-admin", sources)
}

// loopskills mounts the bundle distribution route and the adoption route only when it is given
// a distribution quota. Without one, the console's bundle page asked for adoption, got the
// service's plain-text 404, and showed "the skills registry did not respond" (502), and a
// bundle token opened nothing (#315).
func TestStaging_LoopskillsServesBundleDistributionAndAdoption(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopskills(t), "Deployment", "loopskills")
	if deployment == nil {
		t.Fatal("the loopskills release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	env := map[string]string{}
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		if v, ok := m["value"].(string); ok {
			env[m["name"].(string)] = v
		}
	}
	for _, name := range []string{"LOOPSKILLS_DISTRIBUTION_QUOTA", "LOOPSKILLS_DISTRIBUTION_WINDOW_MS"} {
		n, err := strconv.Atoi(env[name])
		if err != nil || n <= 0 {
			t.Errorf("%s = %q, want a positive integer; zero or unset leaves distribution and adoption unmounted", name, env[name])
		}
	}
}
