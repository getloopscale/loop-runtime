// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The console's Prompts and Guardrails screens on prod-host (#1910) call loopprompt and
// loopguardrails. Both images are private on GHCR, so their publish copies them into
// production's ECR, and the host pulls them with ecr-pull. Each one owns a database on
// platform-postgres with a password secrets.json generates, takes a single use platform-admin
// bootstrap that `prod-host.sh data-plane-keys` spends, and runs on the requests measured on
// staging over seven days.
type agentService struct {
	name, bootstrapEnv string
	extensions         []string
	requestCPU         string
	requestMemory      string
	limitMemory        string
}

var prodHostAgentServices = []agentService{
	// staging, 7 days: 131 MiB max, 108 p95; 14m max.
	{name: "loopprompt", bootstrapEnv: "LOOPPROMPT_ADMIN_BOOTSTRAP_TOKEN", requestCPU: "25m", requestMemory: "160Mi", limitMemory: "384Mi"},
	// staging, 7 days: 155 MiB max, 136 p95; 11m max.
	{name: "loopguardrails", bootstrapEnv: "TRUST_BOOTSTRAP_TOKEN", extensions: []string{"vector"}, requestCPU: "25m", requestMemory: "192Mi", limitMemory: "512Mi"},
	// The API. Its worker, which reads scanned pages, has resources of its own.
	{name: "looprag", bootstrapEnv: "LOOPRAG_ADMIN_BOOTSTRAP_TOKEN", extensions: []string{"vector"}, requestCPU: "50m", requestMemory: "256Mi", limitMemory: "1Gi"},
}

func TestProdHostRunsPromptsAndGuardrailsFromItsECR(t *testing.T) {
	const ecr = "303316376572.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-prod-host/"
	for _, svc := range prodHostAgentServices {
		t.Run(svc.name, func(t *testing.T) {
			if !installsRelease(t, "core.helmfile.yaml.gotmpl", prodHost, svc.name) {
				t.Fatalf("prod-host installs no %s", svc.name)
			}
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, svc.name, environmentOutputs(prodHost)...)
			if got, _ := dig(values, "image", "repository").(string); got != ecr+svc.name {
				t.Errorf("image.repository = %q, want %q", got, ecr+svc.name)
			}
			pulls := []string{}
			for _, s := range asList(dig(values, "imagePullSecrets")) {
				name, _ := dig(s, "name").(string)
				pulls = append(pulls, name)
			}
			if !slices.Equal(pulls, []string{"ecr-pull"}) {
				t.Errorf("imagePullSecrets = %v, want [ecr-pull]", pulls)
			}
			if got := fmt.Sprint(dig(values, "resources", "requests", "cpu")); got != svc.requestCPU {
				t.Errorf("requests.cpu = %s, want %s", got, svc.requestCPU)
			}
			if got := fmt.Sprint(dig(values, "resources", "requests", "memory")); got != svc.requestMemory {
				t.Errorf("requests.memory = %s, want %s", got, svc.requestMemory)
			}
			if got := fmt.Sprint(dig(values, "resources", "limits", "memory")); got != svc.limitMemory {
				t.Errorf("limits.memory = %s, want %s", got, svc.limitMemory)
			}
			if cpu := dig(values, "resources", "limits", "cpu"); cpu != nil {
				t.Errorf("limits.cpu = %v: a CPU limit throttles a service the node has room for", cpu)
			}
		})
	}
}

func TestProdHostGivesPromptsAndGuardrailsTheirDatabaseAndBootstrap(t *testing.T) {
	secrets := prodHostSecrets(t)
	databases := asList(dig(environmentFile(t, prodHost), "platformPostgres", "databases"))
	for _, svc := range prodHostAgentServices {
		t.Run(svc.name, func(t *testing.T) {
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, svc.name, environmentOutputs(prodHost)...)
			user, _ := dig(values, "postgres", "user").(string)
			database, _ := dig(values, "postgres", "database").(string)
			existing, _ := dig(values, "existingSecret").(string)
			own := secrets["loop-runtime-data-plane/"+existing]
			if own == nil {
				t.Fatalf("secrets.json writes no loop-runtime-data-plane/%s, the Secret %s reads", existing, svc.name)
			}
			var declared map[string]any
			for _, d := range databases {
				if name, _ := dig(d, "name").(string); name == database {
					declared, _ = d.(map[string]any)
				}
			}
			if declared == nil {
				t.Fatalf("platformPostgres.databases has no %q", database)
			}
			if owner, _ := declared["owner"].(string); owner != user {
				t.Errorf("database %s is owned by %q, and %s connects as %q", database, owner, svc.name, user)
			}
			if got := anyStrings(declared["extensions"]); !slices.Equal(got, svc.extensions) {
				t.Errorf("database %s has extensions %v, want %v", database, got, svc.extensions)
			}
			roleSecret, _ := declared["passwordSecret"].(string)
			role := secrets["loop-runtime-data-plane/"+roleSecret]
			if role["username"] != user {
				t.Errorf("%s names user %q, want %q", roleSecret, role["username"], user)
			}
			if !strings.HasPrefix(role["password"], "{generated:") || role["password"] != own["postgres-password"] {
				t.Errorf("platform-postgres sets %s's password from %q and %s connects with %q: they must be one generated value",
					user, role["password"], svc.name, own["postgres-password"])
			}
			key := ""
			for _, e := range asList(dig(values, "secretEnv")) {
				if name, _ := dig(e, "name").(string); name == svc.bootstrapEnv {
					key, _ = dig(e, "key").(string)
				}
			}
			if key == "" || !strings.HasPrefix(own[key], "{generated:") {
				t.Errorf("%s reads %s from key %q, which secrets.json does not generate (%q)", svc.name, svc.bootstrapEnv, key, own[key])
			}
		})
	}
}

// The console reaches each service with the address and key the seed writes in
// <service>-platform-admin (loop-runtime-ops seed data-plane-admin-keys).
func TestProdHostConsoleReadsTheKeysOfPromptsAndGuardrails(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "loop-console", "charts/loop-console", environmentOutputs(prodHost)...)
	sources := []string{}
	for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
		if name, _ := dig(d, "metadata", "name").(string); name != "loop-console" {
			continue
		}
		for _, c := range asList(dig(d, "spec", "template", "spec", "containers")) {
			for _, from := range asList(dig(c, "envFrom")) {
				if name, ok := dig(from, "secretRef", "name").(string); ok {
					sources = append(sources, name)
				}
			}
		}
	}
	for _, svc := range prodHostAgentServices {
		if !slices.Contains(sources, svc.name+"-platform-admin") {
			t.Errorf("loop-console reads no %s-platform-admin (it reads %v)", svc.name, sources)
		}
	}
}

// loopprompt sends each tenant's prompt spans to looptrace with the address and mint-write key
// `seed loopprompt-span-export` writes in loopprompt-span-export (data-plane-keys.yaml). It
// reads both from that Secret, optional, so the pod starts before the seed has run, and with
// neither set it refuses nothing and traces nothing.
func TestProdHostPromptsSendsItsSpansToLooptrace(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "loopprompt", environmentOutputs(prodHost)...)
	want := map[string]string{"LOOPPROMPT_OTLP_ENDPOINT": "otlp-endpoint", "LOOPPROMPT_LOOPTRACE_MINT_KEY": "mint-key"}
	for _, e := range asList(dig(values, "secretEnv")) {
		name, _ := dig(e, "name").(string)
		key, ok := want[name]
		if !ok {
			continue
		}
		delete(want, name)
		if secret, _ := dig(e, "secret").(string); secret != "loopprompt-span-export" || dig(e, "key") != key || dig(e, "optional") != true {
			t.Errorf("%s reads %v/%v (optional %v), want loopprompt-span-export/%s, optional", name, dig(e, "secret"), dig(e, "key"), dig(e, "optional"), key)
		}
	}
	for name := range want {
		t.Errorf("loopprompt does not read %s", name)
	}
}

// looprag serves as rag_app, which row level security binds to one workspace, and its worker runs
// as rag_worker. platform-postgres sets the password of each from its role Secret, and the pods
// connect with the one in the Secret `looprag`: they have to be the same generated value. Its
// OpenAI key is a file of its own, so its monthly limit is not shared with another service.
func TestProdHostGivesLoopRagItsRolesAndItsOwnModelKey(t *testing.T) {
	secrets := prodHostSecrets(t)
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "looprag", environmentOutputs(prodHost)...)
	own := secrets["loop-runtime-data-plane/looprag"]
	declared := map[string]string{}
	for _, d := range asList(dig(environmentFile(t, prodHost), "platformPostgres", "databases")) {
		if dig(d, "name") != "looprag" {
			continue
		}
		for _, r := range asList(dig(d, "roles")) {
			name, _ := dig(r, "name").(string)
			declared[name], _ = dig(r, "passwordSecret").(string)
		}
	}
	roles := asList(dig(values, "postgres", "roles"))
	if len(roles) != 2 {
		t.Fatalf("looprag has %d roles, want rag_app and rag_worker", len(roles))
	}
	for _, r := range roles {
		name, _ := dig(r, "name").(string)
		key, _ := dig(r, "passwordKey").(string)
		role := secrets["loop-runtime-data-plane/"+declared[name]]
		if role["username"] != name {
			t.Errorf("platform-postgres reads %s from %q, which names %q", name, declared[name], role["username"])
		}
		if !strings.HasPrefix(role["password"], "{generated:") || role["password"] != own[key] {
			t.Errorf("platform-postgres sets %s's password from %q and looprag connects with %q", name, role["password"], own[key])
		}
	}
	model := own["openai-api-key"]
	for name, data := range secrets {
		for key, value := range data {
			if value == model && (name != "loop-runtime-data-plane/looprag" || key != "openai-api-key") {
				t.Errorf("%s/%s shares looprag's OpenAI key %q", name, key, model)
			}
		}
	}
	if !strings.HasPrefix(model, "{file:") {
		t.Errorf("looprag's OpenAI key is %q, want a file the owner writes", model)
	}
}
