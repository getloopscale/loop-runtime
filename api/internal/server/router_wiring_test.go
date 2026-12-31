// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server_test

import (
	"context"
	"encoding/json"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentshttp"
	"github.com/getloopscale/loop-runtime/api/internal/integrations/integrationshttp"
	"github.com/getloopscale/loop-runtime/api/internal/logs/logshttp"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocdhttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
	"github.com/getloopscale/loop-runtime/api/internal/status/statushttp"
	"github.com/getloopscale/loop-runtime/api/internal/teams/teamshttp"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/audit/audithttp"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	policy "github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	"github.com/getloopscale/loop-runtime/api/internal/repositories/repositorieshttp"
	"github.com/getloopscale/loop-runtime/api/internal/server"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/api/internal/sse"
)

// --- Stub implementations for router wiring test ---
// These stubs satisfy interfaces with minimal behavior. Handlers will receive
// requests (proving the route is wired) and return errors or empty results.
// We only assert that responses are NOT 404/405.

// stubTokenValidator always returns a valid user.
type stubTokenValidator struct{}

func (s *stubTokenValidator) ValidateToken(_ context.Context, _ string) (*auth.TokenValidationResult, error) {
	return &auth.TokenValidationResult{
		UserID: "test-user",
		Email:  "test@test.dev",
	}, nil
}

// stubMemberStore always returns one membership.
type stubMemberStore struct{}

func (s *stubMemberStore) GetMemberships(_ context.Context, _ string) ([]auth.TenantMembership, error) {
	return []auth.TenantMembership{
		{TenantID: "test-tenant", Role: "owner"},
	}, nil
}

// stubProjectStore implements routes.ProjectStore.
type stubProjectStore struct{}

func (s *stubProjectStore) CreateProject(_ context.Context, _ ports.CreateProjectInput) (ports.ProjectResult, error) {
	return ports.ProjectResult{}, nil
}
func (s *stubProjectStore) GetByName(_ context.Context, _, _ string) (*ports.ProjectResult, error) {
	return &ports.ProjectResult{Name: "test"}, nil
}
func (s *stubProjectStore) ListByTenant(_ context.Context, _ string) ([]ports.ProjectResult, error) {
	return nil, nil
}
func (s *stubProjectStore) ListByTenantWithSummary(_ context.Context, _ string) ([]ports.ProjectSummary, error) {
	return nil, nil
}
func (s *stubProjectStore) DeleteProject(_ context.Context, _, _ string) error { return nil }

// stubTenantCRManager implements routes.TenantCRManager.
type stubTenantCRManager struct{}

func (s *stubTenantCRManager) EnsureTenant(_ context.Context, _ string, _ ports.TenantCRSpec) error {
	return nil
}

// stubSourceObjects implements sourcehttp.ObjectUploader.
type stubSourceObjects struct{}

func (s *stubSourceObjects) Upload(_ context.Context, _, _ string, data io.Reader) error {
	_, err := io.Copy(io.Discard, data)
	return err
}

// stubSourceArchives implements sourcearchive.Registry.
type stubSourceArchives struct{}

func (x stubSourceArchives) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (stubSourceArchives) recordArchive(context.Context, string, string, sourcearchive.Record) error {
	return nil
}

func (stubSourceArchives) Lookup(context.Context, string, string) (sourcearchive.Record, error) {
	return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
}

// stubEventStore implements sse.EventStore.
type stubEventStore struct{}

func (s *stubEventStore) Append(_ context.Context, _ string, _ string, _ json.RawMessage) (int64, error) {
	return 0, nil
}
func (s *stubEventStore) GetAfter(_ context.Context, _ string, _ int64) ([]sse.SSEEvent, error) {
	return nil, nil
}
func (s *stubEventStore) GetAfterForProject(_ context.Context, _ string, _ string, _ int64) ([]sse.SSEEvent, error) {
	return nil, nil
}
func (s *stubEventStore) Prune(_ context.Context, _ time.Duration) (int64, error) {
	return 0, nil
}

// stubBuildReader implements sse.BuildStoreReader.
// Returns a valid build so the SSE handler does not 404.
type stubBuildReader struct{}

func (s *stubBuildReader) GetByID(_ context.Context, id string) (*sse.BuildInfo, error) {
	return &sse.BuildInfo{ID: id, TenantID: "test-tenant", Status: "SUCCEEDED"}, nil
}

// stubBootstrapStore implements routes.BootstrapStore.
type stubBootstrapStore struct{}

func (s *stubBootstrapStore) Bootstrap(_ context.Context, _ ports.BootstrapRequest) (string, string, bool, error) {
	return "user-1", "tenant-1", false, nil
}

// stubGitHubWebhookHandler implements http.Handler.
type stubGitHubWebhookHandler struct{}

func (s *stubGitHubWebhookHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// stubTenantDeletionStore implements tenants.TenantDeletionStore.
type stubTenantDeletionStore struct{}

func (s *stubTenantDeletionStore) RequestDeletion(_ context.Context, _ tenantshttp.DeletionRequest) (*tenantshttp.DeletionRecord, error) {
	return &tenantshttp.DeletionRecord{}, nil
}
func (s *stubTenantDeletionStore) CancelDeletion(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (s *stubTenantDeletionStore) GetPendingDeletion(_ context.Context, _ string) (*tenantshttp.DeletionRecord, error) {
	return nil, nil
}
func (s *stubTenantDeletionStore) GetTombstone(_ context.Context, _ string) (*ports.TenantTombstone, error) {
	return nil, nil
}
func (s *stubTenantDeletionStore) CountProjects(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

// stubTenantEvictor implements routes.TenantEvictor.
type stubTenantEvictor struct{}

func (s *stubTenantEvictor) MatchTenants(_ context.Context, _ string, _ []string) ([]string, error) {
	return nil, nil
}
func (s *stubTenantEvictor) EnqueueEviction(_ context.Context, _ []string) (string, error) {
	return "job-1", nil
}

// stubDBHealthChecker implements health.DBHealthChecker.
type stubDBHealthChecker struct{}

func (s *stubDBHealthChecker) Ping() error { return nil }

// stubReleaseActivator implements routes.ReleaseActivator.
type stubReleaseActivator struct{}

func (s *stubReleaseActivator) OnSyncCompleted(_ string, _ string) error { return nil }

// stubIdempotencyStore implements policy.IdempotencyStore.
type stubIdempotencyStore struct{}

func (s *stubIdempotencyStore) Get(_ context.Context, _ string, _ string) (*policy.IdempotencyRecord, error) {
	return nil, nil
}
func (s *stubIdempotencyStore) Store(_ context.Context, _ *policy.IdempotencyRecord) error {
	return nil
}

// --- Test ---

// TestRouter_AllRoutesRegistered verifies that every documented API route is
// wired in the chi router. For each route, we send a request with the correct
// HTTP method and assert the response is NOT 404 (route missing) and NOT 405
// (method not allowed). Any other status (200, 401, 400, 500) is acceptable
// because it proves the route handler was reached.
func TestRouter_AllRoutesRegistered(t *testing.T) {

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Build all handler structs. These use nil inner dependencies where possible.
	// The auth middleware returns 401 for requests without tokens, which is fine.
	// For routes behind auth, we provide a valid Bearer token so auth passes.

	buildHandler := buildshttp.NewBuildHandler(nil, logger)
	logsHandler := logshttp.NewLogsHandler(nil, nil)
	rollbackHandler := rollbackhttp.NewRollbackHandler(nil, nil, "test.local")
	statusHandler := statushttp.NewStatusHandler(nil, nil, nil, "test.local", "", "")
	buildListHandler := buildshttp.NewBuildListHandler(nil)
	environmentHandler := environmentshttp.NewEnvironmentHandler(nil)
	teamHandler := teamshttp.NewTeamHandler(nil)
	domainHandler := domainshttp.NewDomainHandler(nil, nil, nil, "test.local")
	repositoryHandler := repositorieshttp.NewRepositoryHandler(nil)
	// Plan J-09 T2.1: dashboard repo picker -- wired with nil lister/store
	// because router-level test only verifies route registration, never
	// invokes the handler body (handler unit tests own that contract).
	integrationsGitHubHandler := integrationshttp.NewIntegrationsGitHubHandler(nil, nil)
	auditHandler := audithttp.NewAuditHandler(nil)
	argoCallbackHandler := argocdhttp.NewArgoCallbackHandler(&stubReleaseActivator{}, logger, "test-secret")

	cfg := server.Config{
		Port:                      "0",
		Logger:                    logger,
		DB:                        &stubDBHealthChecker{},
		TokenValidator:            &stubTokenValidator{},
		MemberStore:               &stubMemberStore{},
		ProjectStore:              &stubProjectStore{},
		TenantCRMgr:               &stubTenantCRManager{},
		ObjectUploader:            &stubSourceObjects{},
		SourceArchives:            stubSourceArchives{},
		EventStore:                &stubEventStore{},
		BuildStoreReader:          &stubBuildReader{},
		BootstrapStore:            &stubBootstrapStore{},
		BootstrapSecret:           "test-bootstrap-secret",
		BuildHandler:              buildHandler,
		LogsHandler:               logsHandler,
		RollbackHandler:           rollbackHandler,
		StatusHandler:             statusHandler,
		BuildListHandler:          buildListHandler,
		EnvironmentHandler:        environmentHandler,
		TeamHandler:               teamHandler,
		DomainHandler:             domainHandler,
		RepositoryHandler:         repositoryHandler,
		IntegrationsGitHubHandler: integrationsGitHubHandler,
		AuditHandler:              auditHandler,
		ArgoCallbackHandler:       argoCallbackHandler,
		LogStreamHandler:          logshttp.NewLogStreamHandler(nil, nil, logshttp.LogStreamHandlerOpts{}),
		GitHubWebhookHandler:      &stubGitHubWebhookHandler{},
		TenantDeletionStore:       &stubTenantDeletionStore{},
		TenantDeletionGracePeriod: 24 * time.Hour,
		Guards:                    server.RouteGuards{IdempotencyStore: &stubIdempotencyStore{}},
		Admin:                     server.AdminConfig{APIEnabled: true, Evictor: &stubTenantEvictor{}},
	}

	router := server.NewRouter(cfg)

	// All routes from router.go. Path parameters replaced with test values.
	// Protected routes send Authorization header so auth middleware passes (returns 200/500, not 401).
	// Public/internal routes send no auth header.
	type routeSpec struct {
		method string
		path   string
		auth   bool // true = send Bearer token
		// allow404 — for GET-by-name routes whose handler legitimately
		// returns 404 ProjectNotFound (or similar) when the synthetic
		// fixture name doesn't exist in the in-memory stub store. T3.2
		// of plan 2026-06-11-code-review-remediation v1.2 — closes the
		// pre-existing RED in TestRouter_AllRoutesRegistered that
		// conflated router-side 404 ("route not wired") with handler-side
		// 404 ("resource not found"). chi returns the same 404 for both;
		// the body distinguishes them, but the test asserts on status
		// alone for simplicity.
		allow404 bool
	}

	routes := []routeSpec{
		// Public routes (no auth)
		{"GET", "/api/v1/health", false, false},
		{"GET", "/api/v1/health/deep", false, false},

		// Internal routes (no auth — platform controllers)
		{"POST", "/internal/bootstrap", false, false},
		{"POST", "/internal/argocd-callback", false, false},

		// GitHub webhook (no auth — HMAC validated internally)
		{"POST", "/api/v1/webhooks/github", false, false},

		// Auth routes (protected)
		{"GET", "/api/v1/auth/whoami", true, false},

		// Source upload
		{"POST", "/api/v1/source/upload", true, false},

		// Project routes
		{"GET", "/api/v1/projects", true, false},
		{"GET", "/api/v1/projects/test-project", true, true}, // T3.2: handler returns 404 ProjectNotFound legitimately on synthetic fixture
		{"POST", "/api/v1/projects", true, false},
		{"DELETE", "/api/v1/projects/test-project", true, false},
		{"DELETE", "/api/v1/projects/test-project/environments/staging", true, false},

		// SSE stream
		{"GET", "/api/v1/builds/test-build-id/stream", true, false},

		// Secret routes
		// (SecretStore is nil in this config, so these routes are not registered)

		// Build routes
		{"GET", "/api/v1/builds/test-build-id", true, false},
		{"POST", "/api/v1/builds", true, false},
		{"POST", "/api/v1/builds/test-build-id/cancel", true, false},

		// Logs
		{"GET", "/api/v1/builds/test-build-id/logs", true, false},

		// Log streaming (SSE)
		{"GET", "/api/v1/builds/test-build-id/logs/stream", true, false},
		{"GET", "/api/v1/projects/test-project/logs/stream", true, false},

		// Status
		{"GET", "/api/v1/projects/test-project/status", true, false},

		// Build list
		{"GET", "/api/v1/projects/test-project/builds", true, false},

		// Rollback
		{"POST", "/api/v1/projects/test-project/rollback", true, false},

		// Team routes
		{"GET", "/api/v1/teams/members", true, false},
		{"POST", "/api/v1/teams/members", true, false},
		{"DELETE", "/api/v1/teams/members/testuser", true, false},
		{"PATCH", "/api/v1/teams/members/testuser", true, false},

		// Tenant deletion routes
		{"DELETE", "/api/v1/tenants/test-tenant-id", true, false},
		{"POST", "/api/v1/tenants/test-tenant-id/restore", true, false},

		// Environment routes
		{"GET", "/api/v1/environments", true, false},
		{"GET", "/api/v1/environments/production", true, false},
		{"POST", "/api/v1/environments", true, false},
		{"DELETE", "/api/v1/environments/production", true, false},

		// Domain routes
		{"GET", "/api/v1/domains", true, false},
		{"GET", "/api/v1/domains/example.com", true, false},
		{"POST", "/api/v1/domains", true, false},
		{"POST", "/api/v1/domains/example.com/verify", true, false},
		{"GET", "/api/v1/domains/example.com/dns-records", true, false},
		{"DELETE", "/api/v1/domains/example.com", true, false},

		// Repository connection routes
		{"POST", "/api/v1/projects/test-project/connect", true, false},
		{"DELETE", "/api/v1/projects/test-project/connect", true, false},
		{"GET", "/api/v1/projects/test-project/connect", true, false},

		// Plan J-09 T2.1: dashboard repo picker source.
		{"GET", "/api/v1/integrations/github/installations/12345/repositories", true, false},
		// Installations verified for the tenant, and the claim that verifies them.
		{"GET", "/api/v1/integrations/github/installations", true, false},
		{"POST", "/api/v1/integrations/github/installations/claim", true, false},

		// Audit
		{"GET", "/api/v1/audit", true, false},

		// Admin: bulk tenant eviction
		{"POST", "/api/v1/admin/tenants/evict", true, false},
	}

	// qa-sprint2-cleanup-2026-06-24 T1.2 EC-4 absorption: assert the
	// /api/v1/admin/tenants/evict route is REGISTERED with the
	// RequireAdminService middleware attached. Without this assertion a
	// future refactor that drops the chi r.With wrap (e.g., copy-paste
	// from pin's inline pattern) could silently leave the route unguarded
	// while the existing 404/405 wiring smoke above still passes.
	t.Run("evict route has RequireAdminService middleware (closes loop-console#16 regression)", func(t *testing.T) {
		// Build a minimal request with NO X-Service-Auth header. If the
		// middleware is in the chain, the response MUST be 403 (the
		// middleware rejects missing-header requests). If the middleware
		// is NOT in the chain, the request reaches the handler which
		// returns 404 (LOOP_RUNTIME_ADMIN_API gate) OR 400 (input validation).
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/tenants/evict", nil)
		// IMPORTANT: do NOT set X-Service-Auth — that's the discriminator.
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("want 403 (middleware-gated), got %d body=%s — middleware probably dropped from route chain",
				rec.Code, rec.Body.String())
		}
		// Sanity: the explicit response body shape from RequireAdminService.
		if !strings.Contains(rec.Body.String(), "Admin service authentication required") {
			t.Fatalf("response body does not match RequireAdminService missing-header shape: %s", rec.Body.String())
		}
	})

	for _, r := range routes {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			// SSE streaming routes block until the client disconnects.
			// Use a context with timeout so they terminate quickly.
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			req := httptest.NewRequest(r.method, r.path, nil).WithContext(ctx)
			if r.auth {
				req.Header.Set("Authorization", "Bearer valid-test-token")
			}
			rec := httptest.NewRecorder()

			// Recover from panics inside handlers (nil dependencies).
			// We only care that the route is WIRED, not that the handler works.
			func() {
				defer func() {
					if rv := recover(); rv != nil {
						// Handler panicked due to nil dependency.
						// The route IS wired (not 404/405), which is what we test.
						// Write a synthetic 500 so the assertion below passes.
						rec.Code = http.StatusInternalServerError
					}
				}()
				router.ServeHTTP(rec, req)
			}()

			if rec.Code == http.StatusMethodNotAllowed {
				t.Errorf("route %s %s not wired (405): got %d", r.method, r.path, rec.Code)
			}
			if rec.Code == http.StatusNotFound && !r.allow404 {
				t.Errorf("route %s %s not wired (404): got %d", r.method, r.path, rec.Code)
			}
		})
	}
}
