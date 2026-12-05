// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"slices"
	"testing"
)

// Customers restore one of their databases to a past time (getloopscale/loop-runtime#271).
// loopdatabases asks by creating a DatabaseRestore in the tenant namespace; the platform
// operator runs it as a Job under the cluster's restore account, which alone may exec into the
// database pods. These tests hold that split on the staging render.

// rules returns the rules of a rendered Role, as {apiGroup/resource: verbs}.
func roleRules(t *testing.T, role map[string]any) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for _, r := range dig(role, "rules").([]any) {
		rule := r.(map[string]any)
		for _, g := range rule["apiGroups"].([]any) {
			for _, res := range rule["resources"].([]any) {
				key := g.(string) + "/" + res.(string)
				for _, v := range rule["verbs"].([]any) {
					got[key] = append(got[key], v.(string))
				}
			}
		}
	}
	return got
}

func TestStaging_TheRestoreAccountMayExecIntoTheTenantPods(t *testing.T) {
	rendered := renderStagingTenantPostgres(t)
	if renderedObject(t, rendered, "ServiceAccount", "tenant-postgres-1-database-restore") == nil {
		t.Fatal("tenant-postgres-1 renders no restore service account")
	}
	role := renderedObject(t, rendered, "Role", "tenant-postgres-1-database-restore")
	if role == nil {
		t.Fatal("tenant-postgres-1 renders no restore Role")
	}
	rules := roleRules(t, role)
	if !slices.Contains(rules["/pods/exec"], "create") {
		t.Errorf("the restore account cannot exec into the database pods: %v", rules)
	}
	if !slices.Contains(rules["postgresql.cnpg.io/clusters"], "create") {
		t.Errorf("the restore account cannot create the temporary cluster: %v", rules)
	}
}

// The account loopdatabases runs as may ask for a restore and read the backups, and nothing
// that reaches the data: no exec, no pod, no Secret, no Cluster.
func TestStaging_LoopdatabasesMayOnlyAskForARestore(t *testing.T) {
	rendered := renderStagingTenantPostgres(t)
	binding := renderedObject(t, rendered, "RoleBinding", "tenant-postgres-1-database-restore-requester")
	if binding == nil {
		t.Fatal("tenant-postgres-1 binds no requester of restores")
	}
	subjects := dig(binding, "subjects").([]any)
	if len(subjects) != 1 {
		t.Fatalf("requesters = %v, want loopdatabases alone", subjects)
	}
	s := subjects[0].(map[string]any)
	if s["name"] != "loopdatabases" || s["namespace"] != "loop-runtime-data-plane" {
		t.Errorf("requester = %v/%v, want loop-runtime-data-plane/loopdatabases", s["namespace"], s["name"])
	}
	rules := roleRules(t, renderedObject(t, rendered, "Role", "tenant-postgres-1-database-restore-requester"))
	for key := range rules {
		if key != "runtime.getloopscale.com/databaserestores" && key != "postgresql.cnpg.io/backups" {
			t.Errorf("the requester may touch %s %v", key, rules[key])
		}
	}
	if !slices.Contains(rules["runtime.getloopscale.com/databaserestores"], "create") {
		t.Errorf("the requester cannot create a DatabaseRestore: %v", rules)
	}
}

func TestStaging_LoopdatabasesRunsAsItsOwnAccountWithTheAPIToken(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopdatabases(t), "Deployment", "loopdatabases")
	if deployment == nil {
		t.Fatal("the loopdatabases release renders no Deployment")
	}
	pod := dig(deployment, "spec", "template", "spec").(map[string]any)
	if pod["serviceAccountName"] != "loopdatabases" || pod["automountServiceAccountToken"] != true {
		t.Errorf("loopdatabases runs as %v with automountServiceAccountToken %v, want loopdatabases and true",
			pod["serviceAccountName"], pod["automountServiceAccountToken"])
	}
	if !containerEnvNames(t, deployment)["LOOPDATABASES_RESTORE_NAMESPACE"] {
		t.Error("loopdatabases is not told where to ask for restores (LOOPDATABASES_RESTORE_NAMESPACE)")
	}
}

func TestStaging_ThePlatformOperatorRunsRestoresFromThePublishedImage(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-platform-operator",
		"charts/loop-runtime-platform-operator", stagingOutputs...)
	config := renderedObject(t, rendered, "ConfigMap", "loop-runtime-platform-operator")
	if config == nil {
		t.Fatal("the platform operator release renders no ConfigMap")
	}
	env := map[string]string{}
	for k, v := range dig(config, "data").(map[string]any) {
		env[k], _ = v.(string)
	}
	if !regexp.MustCompile(`^ghcr\.io/getloopscale/loop-runtime-ops:develop-[0-9a-f]{7}$`).MatchString(env["DATABASE_RESTORE_IMAGE"]) {
		t.Errorf("DATABASE_RESTORE_IMAGE = %q, want loop-runtime-ops at a develop build", env["DATABASE_RESTORE_IMAGE"])
	}
	if env["DATABASE_RESTORE_NAMESPACE"] != "loop-runtime-tenant-databases" {
		t.Errorf("DATABASE_RESTORE_NAMESPACE = %q", env["DATABASE_RESTORE_NAMESPACE"])
	}
	role := renderedObject(t, rendered, "Role", "loop-runtime-platform-operator-database-restore")
	if role == nil {
		t.Fatal("the platform operator gets no Role in the tenant namespace")
	}
	rules := roleRules(t, role)
	if _, ok := rules["/pods/exec"]; ok {
		t.Errorf("the platform operator may exec into the database pods: %v", rules)
	}
	if !slices.Contains(rules["batch/jobs"], "create") {
		t.Errorf("the platform operator cannot create the restore Job: %v", rules)
	}
}
