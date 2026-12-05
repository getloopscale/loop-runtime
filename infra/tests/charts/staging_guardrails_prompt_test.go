// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strings"
	"testing"
)

// loopguardrails and loopprompt run on staging as the other data-plane services do: one
// release of the data-plane-service chart each, its data in a database of its own on
// platform-postgres, its Secrets read from the platform secret.
var guardrailsAndPrompt = []struct {
	service    string
	port       int
	runAsUser  int
	extensions []string
	// The variable the service reads its database address from, and the one the token
	// its first platform-admin key is minted with arrives in.
	uriEnv, bootstrapEnv string
}{
	{"loopguardrails", 8080, 1000, []string{"vector"}, "LOOPGUARDRAILS_PG_URI", "TRUST_BOOTSTRAP_TOKEN"},
	{"loopprompt", 3000, 65532, nil, "LOOPPROMPT_PG_URI", "LOOPPROMPT_ADMIN_BOOTSTRAP_TOKEN"},
}

func containerEnvNames(t *testing.T, deployment map[string]any) map[string]bool {
	t.Helper()
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	if len(containers) == 0 {
		t.Fatal("the Deployment has no container")
	}
	names := map[string]bool{}
	env, _ := dig(containers[0].(map[string]any), "env").([]any)
	for _, e := range env {
		name, _ := dig(e.(map[string]any), "name").(string)
		names[name] = true
	}
	return names
}

func TestStaging_RunsGuardrailsAndPromptOnThePlatformPostgres(t *testing.T) {
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)

	for _, tc := range guardrailsAndPrompt {
		if !releaseInEnvironment(t, "staging", tc.service).Installed {
			t.Errorf("staging does not install the %s release", tc.service)
			continue
		}
		db := renderedObject(t, database, "Database", "platform-postgres-"+tc.service)
		if db == nil {
			t.Errorf("platform-postgres renders no Database for %s", tc.service)
			continue
		}
		if got := dig(db, "spec", "owner"); got != tc.service {
			t.Errorf("the %s database is owned by %v, want %s", tc.service, got, tc.service)
		}
		var declared []string
		extensions, _ := dig(db, "spec", "extensions").([]any)
		for _, e := range extensions {
			name, _ := dig(e.(map[string]any), "name").(string)
			declared = append(declared, name)
		}
		if strings.Join(declared, ",") != strings.Join(tc.extensions, ",") {
			t.Errorf("the %s database declares the extensions %v, want %v", tc.service, declared, tc.extensions)
		}

		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", tc.service,
			"infra/helm/data-plane-service", stagingOutputs...)
		if len(renderedObjectsOfKind(t, release, "StatefulSet")) != 0 {
			t.Errorf("the %s release runs a PostgreSQL of its own", tc.service)
		}
		if renderedObject(t, release, "ExternalSecret", tc.service+"-postgres-role") == nil {
			t.Errorf("the %s release does not write the Secret its database role reads", tc.service)
		}
	}
}

func TestStaging_GuardrailsAndPromptRunTheImagesTheirRepositoriesPublish(t *testing.T) {
	for _, tc := range guardrailsAndPrompt {
		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", tc.service,
			"infra/helm/data-plane-service", stagingOutputs...)
		deployment := renderedObject(t, release, "Deployment", tc.service)
		if deployment == nil {
			t.Errorf("the %s release renders no Deployment", tc.service)
			continue
		}
		containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
		container := containers[0].(map[string]any)

		image, _ := dig(container, "image").(string)
		want := "ghcr.io/getloopscale/" + tc.service
		if !regexp.MustCompile("^" + regexp.QuoteMeta(want) + `:develop-[0-9a-f]{7}$`).MatchString(image) {
			t.Errorf("%s runs %q, want %s at a develop build", tc.service, image, want)
		}
		ports, _ := dig(container, "ports").([]any)
		if len(ports) != 1 || dig(ports[0].(map[string]any), "containerPort") != tc.port {
			t.Errorf("%s listens on %v, want the image's port %d", tc.service, ports, tc.port)
		}
		if got := dig(deployment, "spec", "template", "spec", "securityContext", "runAsUser"); got != tc.runAsUser {
			t.Errorf("%s runs as uid %v, want the image's user %d", tc.service, got, tc.runAsUser)
		}

		env := containerEnvNames(t, deployment)
		for _, name := range []string{tc.uriEnv, tc.bootstrapEnv} {
			if !env[name] {
				t.Errorf("%s is not given %s", tc.service, name)
			}
		}
	}
}

// Both services apply their migrations when they start, with no lock between replicas.
// Two pods starting together would race on the schema, so each runs one replica and no
// autoscaler until its migrations are serialised.
func TestStaging_GuardrailsAndPromptRunOneReplica(t *testing.T) {
	for _, tc := range guardrailsAndPrompt {
		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", tc.service,
			"infra/helm/data-plane-service", stagingOutputs...)
		if len(renderedObjectsOfKind(t, release, "HorizontalPodAutoscaler")) != 0 {
			t.Errorf("the %s release renders an autoscaler; its boot migrations are not safe with two replicas", tc.service)
		}
		deployment := renderedObject(t, release, "Deployment", tc.service)
		if got := dig(deployment, "spec", "replicas"); got != 1 {
			t.Errorf("%s: replicas = %v, want 1", tc.service, got)
		}
	}
}

// The platform secret holds a placeholder where the OpenAI key goes. Given a key,
// loopguardrails classifies through the model, and with the placeholder every call would
// fail. Without one it classifies by rule, which is what staging can run. The demo
// tenant is development data and has no place in a deployed service.
func TestStaging_GuardrailsRunsWithoutAProviderKeyOrDemoData(t *testing.T) {
	release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopguardrails",
		"infra/helm/data-plane-service", stagingOutputs...)
	env := containerEnvNames(t, renderedObject(t, release, "Deployment", "loopguardrails"))
	for _, name := range []string{"OPENAI_API_KEY", "LOOPGUARDRAILS_BOOTSTRAP_TENANT"} {
		if env[name] {
			t.Errorf("loopguardrails is given %s on staging", name)
		}
	}
}
