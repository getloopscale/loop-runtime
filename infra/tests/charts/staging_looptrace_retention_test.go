// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// looptrace's owner is confined by row level security on the platform's PostgreSQL, so
// retention runs as looptrace_worker, the role its cross-workspace policies name
// (loop-trace#18). The worker drops partitions of spans, which only the owner may, so it
// is a member of the owner. With retention on and no such connection, looptrace refuses
// to start.
func TestStaging_LooptraceRetentionRunsAsAWorkerMemberOfTheOwner(t *testing.T) {
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	var worker map[string]any
	roles, _ := dig(renderedObject(t, database, "Cluster", "platform-postgres"), "spec", "managed", "roles").([]any)
	for _, r := range roles {
		if role, _ := r.(map[string]any); role["name"] == "looptrace_worker" {
			worker = role
		}
	}
	if worker == nil {
		t.Fatal("platform-postgres does not create the role looptrace_worker")
	}
	if in, _ := worker["inRoles"].([]any); len(in) != 1 || in[0] != "looptrace" {
		t.Errorf("looptrace_worker inRoles = %v, want [looptrace]", worker["inRoles"])
	}
	for _, privilege := range []string{"superuser", "bypassrls"} {
		if worker[privilege] == true {
			t.Errorf("looptrace_worker is granted %s", privilege)
		}
	}
	secret, _ := dig(worker, "passwordSecret", "name").(string)

	release := renderStagingLooptrace(t)
	if renderedObject(t, release, "ExternalSecret", secret) == nil {
		t.Errorf("the looptrace release does not write %s, the Secret looptrace_worker reads its password from", secret)
	}
	deployment := renderedObject(t, release, "Deployment", "looptrace")
	if deployment == nil {
		t.Fatal("the looptrace release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	values := map[string]any{}
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		name, _ := m["name"].(string)
		values[name] = m["value"]
	}
	uri, _ := values["LOOPTRACE_WORKER_PG_URI"].(string)
	if want := "postgres://looptrace_worker:"; len(uri) < len(want) || uri[:len(want)] != want {
		t.Errorf("LOOPTRACE_WORKER_PG_URI = %q, want a URI as looptrace_worker", uri)
	}
	if values["LOOPTRACE_RETENTION_DAYS"] == nil {
		t.Error("LOOPTRACE_RETENTION_DAYS is unset: staging never runs the retention sweep")
	}
}
