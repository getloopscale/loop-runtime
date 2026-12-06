// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secrets

import (
	"os"
	"strings"
	"testing"
)

// dataPlaneLiterals runs generate-secrets.sh for one environment and returns every
// Secret it wrote, as name → key → value.
func dataPlaneLiterals(t *testing.T, env string, extraEnv ...string) map[string]map[string]string {
	t.Helper()
	record := t.TempDir() + "/secrets.tsv"
	run := runScript(t, "../../helmfile/scripts/generate-secrets.sh", dbRolesProfile,
		append([]string{secretRecordEnv + "=" + record}, extraEnv...), env, "core")
	if run.code != 0 {
		t.Fatalf("generate-secrets.sh failed:\n%s", run)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the script created no Secret at all: %v\n%s", err, run)
	}
	got := map[string]map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, literal, _ := strings.Cut(line, "\t")
		key, value, _ := strings.Cut(literal, "=")
		if got[name] == nil {
			got[name] = map[string]string{}
		}
		got[name][key] = value
	}
	return got
}

var dataPlaneSecrets = []string{"loop-runtime-memory", "loop-runtime-rag", "loop-runtime-lens"}

// dev-public's data plane runs from Helmfile (#446); each service reads its database
// password, its admin bootstrap token and the model provider key from one Secret named
// after its release.
func TestGenerateSecretsGivesEachDataPlaneServiceItsSecret(t *testing.T) {
	got := dataPlaneLiterals(t, "dev-public", "LOOP_RUNTIME_OPENAI_API_KEY=sk-test", "LOOP_RUNTIME_DATA_PLANE_ADMIN_BOOTSTRAP_TOKEN=dp-boot")
	for _, name := range dataPlaneSecrets {
		s := got[name]
		if len(s["postgres-password"]) < 32 {
			t.Errorf("%s: postgres-password missing or short (len %d)", name, len(s["postgres-password"]))
		}
		if s["openai-api-key"] != "sk-test" {
			t.Errorf("%s: openai-api-key is not the operator's key", name)
		}
		if s["admin-bootstrap-token"] != "dp-boot" {
			t.Errorf("%s: admin-bootstrap-token is not the operator's token", name)
		}
	}
}

// Without the operator's token each service still gets one, random — never empty,
// which would leave the admin surface without a credential to check against.
func TestGenerateSecretsGeneratesADataPlaneBootstrapTokenWhenNoneIsGiven(t *testing.T) {
	got := dataPlaneLiterals(t, "dev-public", "LOOP_RUNTIME_OPENAI_API_KEY=sk-test")
	for _, name := range dataPlaneSecrets {
		if v := got[name]["admin-bootstrap-token"]; len(v) < 32 {
			t.Errorf("%s: admin-bootstrap-token missing or short (len %d)", name, len(v))
		}
	}
}

// Only dev-public runs the data plane from this repository; no other environment gets
// its namespace or Secrets.
func TestGenerateSecretsLeavesTheDataPlaneOutOfOtherEnvironments(t *testing.T) {
	got := dataPlaneLiterals(t, "standalone")
	for _, name := range dataPlaneSecrets {
		if _, ok := got[name]; ok {
			t.Errorf("standalone got the %s Secret", name)
		}
	}
}

// A service that serves requests through a non-owner role (loop-runtime-memory's themory_app,
// which the data-plane chart creates) reads that role's password from its Secret,
// generated and preserved like the database password.
func TestGenerateSecretsGivesEachDataPlaneServiceAnApplicationRolePassword(t *testing.T) {
	got := dataPlaneLiterals(t, "dev-public", "LOOP_RUNTIME_OPENAI_API_KEY=sk-test")
	for _, name := range dataPlaneSecrets {
		pw := got[name]["app-role-password"]
		if len(pw) < 32 {
			t.Errorf("%s: app-role-password missing or short (len %d)", name, len(pw))
		}
		if pw == got[name]["postgres-password"] {
			t.Errorf("%s: app-role-password reuses the owner's password", name)
		}
	}
}

// A service whose worker connects as its own role (loop-runtime-rag's rag_worker, #474) reads that
// role's password from the same Secret, distinct from the app role's and the owner's.
func TestGenerateSecretsGivesEachDataPlaneServiceAWorkerRolePassword(t *testing.T) {
	got := dataPlaneLiterals(t, "dev-public", "LOOP_RUNTIME_OPENAI_API_KEY=sk-test")
	for _, name := range dataPlaneSecrets {
		pw := got[name]["worker-role-password"]
		if len(pw) < 32 {
			t.Errorf("%s: worker-role-password missing or short (len %d)", name, len(pw))
		}
		if pw == got[name]["app-role-password"] || pw == got[name]["postgres-password"] {
			t.Errorf("%s: worker-role-password reuses another role's password", name)
		}
	}
}
