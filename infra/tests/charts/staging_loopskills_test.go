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
	// The service limits nobody unless both are set.
	for _, name := range []string{"LOOPSKILLS_RATE_LIMIT_READ", "LOOPSKILLS_RATE_LIMIT_WRITE"} {
		limit, _ := env[name].(string)
		if n, err := strconv.Atoi(limit); err != nil || n <= 0 {
			t.Errorf("%s = %v, want a positive number of requests", name, env[name])
		}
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

// The API and the workers are separate processes of one image. Each connects as a role of its
// own, which row level security binds, and only the migration connects as the owner.
func TestStaging_LoopskillsServesAndWorksAsSeparateRoles(t *testing.T) {
	release := renderStagingLoopskills(t)
	for name, want := range map[string]struct{ component, role, process string }{
		"loopskills":        {"app", "loopskills_api", "api"},
		"loopskills-worker": {"worker", "loopskills_worker", "worker"},
	} {
		deployment := renderedObject(t, release, "Deployment", name)
		if deployment == nil {
			t.Fatalf("the loopskills release renders no Deployment %s", name)
		}
		container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
		if got := container["name"]; got != want.component {
			t.Errorf("%s runs the container %v, want %s", name, got, want.component)
		}
		// The last argument names the process, and the variable does when there is none.
		process := loopskillsEnv(container)["LOOPSKILLS_PROCESS"]
		if command, _ := container["command"].([]any); len(command) > 0 {
			process, _ = command[len(command)-1].(string)
		}
		if process != want.process {
			t.Errorf("%s runs the %q process, want %s", name, process, want.process)
		}
		if uri := loopskillsEnv(container)["LOOPSKILLS_PG_URI"]; !strings.Contains(uri, "//"+want.role+":") {
			t.Errorf("%s connects to %q, want the role %s", name, uri, want.role)
		}
		if container["readinessProbe"] == nil {
			t.Errorf("%s has no readiness probe", name)
		}
	}

	pod := dig(renderedObject(t, release, "Deployment", "loopskills"), "spec", "template", "spec")
	initContainers, _ := dig(pod.(map[string]any), "initContainers").([]any)
	for _, c := range initContainers {
		migrate := c.(map[string]any)
		if migrate["name"] != "migrate" {
			continue
		}
		env := loopskillsEnv(migrate)
		if !strings.Contains(env["LOOPSKILLS_MIGRATE_PG_URI"], "//loopskills:") {
			t.Errorf("the migration connects to %q, want the owner of the database", env["LOOPSKILLS_MIGRATE_PG_URI"])
		}
		if env["LOOPSKILLS_API_DB_ROLE"] != "loopskills_api" || env["LOOPSKILLS_WORKER_DB_ROLE"] != "loopskills_worker" {
			t.Errorf("the migration grants the tables to %q and %q", env["LOOPSKILLS_API_DB_ROLE"], env["LOOPSKILLS_WORKER_DB_ROLE"])
		}
		return
	}
	t.Error("no init container migrates the schema, and neither role may change it")
}

func loopskillsEnv(container map[string]any) map[string]string {
	env := map[string]string{}
	list, _ := container["env"].([]any)
	for _, e := range list {
		m := e.(map[string]any)
		if v, ok := m["value"].(string); ok {
			env[m["name"].(string)] = v
		}
	}
	return env
}

func TestLoopskillsKeepsItsArchivesInItsOwnBucket(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loopskills",
			"infra/helm/data-plane-service", outputs...)
		role, _ := dig(renderedObject(t, release, "ServiceAccount", "loopskills"),
			"metadata", "annotations", "eks.amazonaws.com/role-arn").(string)
		if !regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/.+-core-loopskills$`).MatchString(role) {
			t.Errorf("%s: role annotation = %q, want the <namePrefix>-core-loopskills role", env, role)
		}
		for _, name := range []string{"loopskills", "loopskills-worker"} {
			deployment := renderedObject(t, release, "Deployment", name)
			if deployment == nil {
				t.Fatalf("%s: no Deployment %s", env, name)
			}
			if got := dig(deployment, "spec", "template", "spec", "serviceAccountName"); got != "loopskills" {
				t.Errorf("%s: %s runs as the service account %v, want loopskills", env, name, got)
			}
			container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
			vars := loopskillsEnv(container)
			if !regexp.MustCompile(`-skill-archives-[0-9]{12}$`).MatchString(vars["LOOPSKILLS_S3_BUCKET"]) {
				t.Errorf("%s: %s writes to %q, want <namePrefix>-skill-archives-<account>", env, name, vars["LOOPSKILLS_S3_BUCKET"])
			}
			if vars["LOOPSKILLS_S3_PUBLIC_ENDPOINT"] == "" {
				t.Errorf("%s: %s signs no address a client outside the cluster can reach", env, name)
			}
			// The bucket is reached with the role, never with a long-lived key.
			if containerEnvNames(t, deployment)["LOOPSKILLS_S3_ACCESS_KEY_ID"] {
				t.Errorf("%s: %s is given an S3 key", env, name)
			}
		}
	}
}
