// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// The load and capacity benches upload a project and then submit its build
// with pkg/sourceupload. Here both calls go over HTTP, one after the other, to
// the real upload and build handlers on PostgreSQL: the build resolves the
// archive the upload stored, and every field the bench declares reaches the
// workflow the orchestrator submits.
func TestABenchUploadThenSubmissionBuildsTheUploadedArchiveWithEveryField(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tenant, other = "bench-chain-uid", "acct-bench-chain", "tn-bench-chain-a", "tn-bench-chain-b"
	forgetBuilds(t, tenant, other)
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, tenant, other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, tenant, other)
	})

	adapter := tenantScopedRequestPool(t, 4)
	sources := &store.PostgresSourceArchiveStore{DB: adapter}
	objects := &dirObjects{root: t.TempDir()}
	workflows := &capturedWorkflows{}
	orch := journeyOrchestrator(adapter, sources, workflows)
	uploads := sourcehttp.NewSourceHandler(objects, sources)
	buildRoutes := buildshttp.NewBuildHandler(&buildsadapter.BuildOrchestratorAdapter{Orch: orch, BuildStore: store.NewBuildStoreSqlc(adapter)}, slog.Default())

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/source/upload", uploads.Upload)
	mux.HandleFunc("POST /api/v1/builds", buildRoutes.Create)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := routestest.DefaultUserContext()
		user.TenantID = tenant
		user.UserID = owner
		mux.ServeHTTP(w, routestest.WithAuth(r.WithContext(dbtx.WithTenantScope(r.Context(), tenant)), user))
	}))
	t.Cleanup(server.Close)

	services := []sourceupload.Service{
		{Name: "web", Runtime: "node", Port: 3001, Start: "node server.js", Build: "dockerfile", Health: "/ready"},
		{Name: "jobs", Runtime: "node", Type: "worker", Port: 3002, Start: "node server.js"},
	}
	manifest, err := sourceupload.ServicesJSON("shop", services)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sha, err := sourceupload.Upload(ctx, server.Client(), server.URL, func(*http.Request) {}, manifest, journeyTarGz(t))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"project_id": "shop", "environment": "production", "commit_sha": sha, "apps": sourceupload.BuildApps(services),
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Post(server.URL+"/api/v1/builds", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit answered %d, want 202", resp.StatusCode)
	}

	spec := workflows.last(t)
	if spec.SourceDigest == "" || !strings.Contains(storedKey(t, sources, tenant, sha), spec.SourceDigest) {
		t.Fatalf("the build resolved %q, not the archive the upload stored under %s", spec.SourceDigest, sha)
	}
	if len(spec.Apps) != 2 {
		t.Fatalf("the workflow carries %d apps, want 2: %+v", len(spec.Apps), spec.Apps)
	}
	byName := map[string]int{spec.Apps[0].Name: 0, spec.Apps[1].Name: 1}
	web, jobs := spec.Apps[byName["web"]], spec.Apps[byName["jobs"]]
	if web.Port != 3001 || web.Start != "node server.js" || web.Build != "dockerfile" || web.HealthPath != "/ready" || web.Runtime != "node" {
		t.Errorf("web reached the workflow as %+v", web)
	}
	if jobs.Type != "worker" || jobs.Port != 3002 {
		t.Errorf("jobs reached the workflow as %+v", jobs)
	}
	assertJourneyProject(t, runCloneStep(t, renderedCloneScript(t), sourceUnpackBinary(t), objects, taskArguments(t, renderedWorkflow(t, spec), "clone-repo")).workspace)
}
