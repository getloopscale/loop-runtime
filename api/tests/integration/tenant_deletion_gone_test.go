// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	mwauth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/server"
)

// GET /api/v1/tenants/{id}/deletion once the team is gone (#2030). The purge removes the team and
// every membership, so the request can no longer be authorized by a membership: the user who asked
// for the deletion is told 410 TENANT_DELETED, and anyone else gets the refusal a team they never
// belonged to gets, which does not say the team existed.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run TenantDeletionOfAGoneTeam -v

const (
	goneTeamOwner    = "gone-team-owner-uid"
	goneTeamStranger = "gone-team-stranger-uid"
	goneTeamAccount  = "acct-gone-team"
	goneTeamKept     = "tn-gone-team-kept"
	goneTeam         = "tn-gone-team-deleted"
	// goneTeamService is the shared secret of a trusted service acting for a user, such as the
	// console or the journeys, which call the API with X-Service-Auth.
	goneTeamService = "gone-team-service-secret"
)

// tokenUsers authenticates a bearer token as the user it names.
type tokenUsers map[string]mwauth.TokenValidationResult

func (u tokenUsers) ValidateToken(_ context.Context, token string) (*mwauth.TokenValidationResult, error) {
	if r, ok := u[token]; ok {
		return &r, nil
	}
	return nil, mwauth.ErrInvalidToken
}

// goneTeamRouter is the API's router over the database, with the stores and pools production
// gives the tenant routes: the request pool scoped to the caller, and the cross-tenant pool for
// memberships and the deletion scheduler.
func goneTeamRouter(t *testing.T) http.Handler {
	t.Helper()
	requireTheWorkerRolesOwnPrivileges(t)
	crossTenant := &db.PgxAdapter{Pool: workerPool(t)}
	return server.NewRouter(server.Config{
		Logger: slog.Default(),
		Auth:   mwauth.NewAuthenticator(mwauth.Config{ServiceSecret: goneTeamService}),
		TokenValidator: tokenUsers{
			"owner-token":    {UserID: goneTeamOwner, Email: goneTeamOwner + "@e2e.test"},
			"stranger-token": {UserID: goneTeamStranger, Email: goneTeamStranger + "@e2e.test"},
		},
		MemberStore:               &store.PostgresMembershipStore{DB: crossTenant},
		TenantDeletionStore:       store.NewTenantDeletionStoreSqlc(tenantScopedRequestPool(t, 4)),
		TenantDeletionScheduler:   store.NewTenantDeletionSchedulerSqlc(crossTenant),
		TenantDeletionGracePeriod: time.Hour,
	})
}

// goneTeamSeed seeds an Account with two teams, the owner a member of both, and a stranger who
// belongs only to the team that is kept. The Account's subscription is on the kept team, so the
// other one can be deleted.
func goneTeamSeed(t *testing.T) {
	t.Helper()
	seed := openSeed(t)
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM tenant_tombstones WHERE tenant_id = '` + goneTeam + `'`,
			`DELETE FROM tenants_pending_deletion WHERE tenant_id = '` + goneTeam + `'`,
			`DELETE FROM tenant_members WHERE user_id = '` + goneTeamStranger + `'`,
			`DELETE FROM users WHERE id = '` + goneTeamStranger + `'`,
		} {
			if _, err := seed.Exec(q); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
		projectCapCleanup(t, seed, goneTeamOwner)
	}
	cleanup()
	t.Cleanup(cleanup)
	projectCapSeed(t, seed, goneTeamOwner, goneTeamAccount, goneTeamKept, goneTeam, "pro")
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'owner'), ($3, $2, 'owner')`, []any{goneTeamKept, goneTeamOwner, goneTeam}},
		{`INSERT INTO users (id, email, display_name, username) VALUES ($1, $1 || '@e2e.test', 'S', $1)`, []any{goneTeamStranger}},
		{`INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'member')`, []any{goneTeamKept, goneTeamStranger}},
	} {
		if _, err := seed.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}
}

// purgeGoneTeam ends the team's grace period and runs the deletion worker's purge on it, as the
// worker does once the team's projects are gone.
func purgeGoneTeam(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	pool := workerPool(t)
	if _, err := pool.Exec(ctx, `UPDATE tenants_pending_deletion SET grace_until = now() - interval '1 second' WHERE tenant_id = $1`, goneTeam); err != nil {
		t.Fatalf("end the grace period: %v", err)
	}
	queue := &store.PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	claims, err := queue.ClaimDue(ctx, 50, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	purged := false
	for _, c := range claims {
		if c.TenantID != goneTeam {
			continue
		}
		if _, err := queue.Purge(ctx, c); err != nil {
			t.Fatalf("purge %s: %v", goneTeam, err)
		}
		purged = true
	}
	if !purged {
		t.Fatalf("the deletion of %s was not claimed (claims: %+v)", goneTeam, claims)
	}
}

type goneTeamAnswer struct {
	status int
	code   string
	body   string
}

func askGoneTeam(t *testing.T, router http.Handler, method, path, token string) goneTeamAnswer {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Loop-Runtime-Tenant", goneTeam)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var refusal struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &refusal)
	return goneTeamAnswer{status: rec.Code, code: refusal.Code, body: rec.Body.String()}
}

func TestTenantDeletionOfAGoneTeamAnswers410ToTheUserWhoAskedForIt(t *testing.T) {
	router := goneTeamRouter(t)
	goneTeamSeed(t)
	deletion := "/api/v1/tenants/" + goneTeam + "/deletion"

	if got := askGoneTeam(t, router, http.MethodDelete, "/api/v1/tenants/"+goneTeam, "owner-token"); got.status != http.StatusAccepted {
		t.Fatalf("the owner's DELETE answered %d %s, want 202", got.status, got.body)
	}
	if got := askGoneTeam(t, router, http.MethodGet, deletion, "owner-token"); got.status != http.StatusOK || !strings.Contains(got.body, `"pending_deletion"`) {
		t.Fatalf("during the grace period GET %s answered %d %s, want 200 pending_deletion", deletion, got.status, got.body)
	}
	purgeGoneTeam(t)

	got := askGoneTeam(t, router, http.MethodGet, deletion, "owner-token")
	if got.status != http.StatusGone || got.code != "TENANT_DELETED" {
		t.Fatalf("once the team is gone GET %s answered the user who asked for its deletion %d %s, want 410 TENANT_DELETED",
			deletion, got.status, got.body)
	}
}

// askGoneTeamAsService asks as a trusted service acting for the user, with the shared secret and
// the user and the team it names, as the console and the journeys do.
func askGoneTeamAsService(t *testing.T, router http.Handler, path, userID string) goneTeamAnswer {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Service-Auth", goneTeamService)
	req.Header.Set("X-Loop-Runtime-User-ID", userID)
	req.Header.Set("X-Loop-Runtime-Email", userID+"@e2e.test")
	req.Header.Set("X-Loop-Runtime-Tenant", goneTeam)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var refusal struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &refusal)
	return goneTeamAnswer{status: rec.Code, code: refusal.Code, body: rec.Body.String()}
}

// A service acting for the user gets the same answers: on staging the journeys ask this way, and
// a route that took only a user's token refused them with 401.
func TestTenantDeletionOfAGoneTeamAnswersAServiceActingForAUserAsItAnswersTheUser(t *testing.T) {
	router := goneTeamRouter(t)
	goneTeamSeed(t)
	deletion := "/api/v1/tenants/" + goneTeam + "/deletion"

	if got := askGoneTeam(t, router, http.MethodDelete, "/api/v1/tenants/"+goneTeam, "owner-token"); got.status != http.StatusAccepted {
		t.Fatalf("the owner's DELETE answered %d %s, want 202", got.status, got.body)
	}
	if got := askGoneTeamAsService(t, router, deletion, goneTeamOwner); got.status != http.StatusOK || !strings.Contains(got.body, `"pending_deletion"`) {
		t.Fatalf("during the grace period GET %s for the owner answered %d %s, want 200 pending_deletion", deletion, got.status, got.body)
	}
	purgeGoneTeam(t)
	if got := askGoneTeamAsService(t, router, deletion, goneTeamOwner); got.status != http.StatusGone || got.code != "TENANT_DELETED" {
		t.Fatalf("once the team is gone GET %s for the owner answered %d %s, want 410 TENANT_DELETED", deletion, got.status, got.body)
	}
	if got := askGoneTeamAsService(t, router, deletion, goneTeamStranger); got.status != http.StatusForbidden || got.code != "TENANT_NOT_FOUND" {
		t.Fatalf("once the team is gone GET %s for the stranger answered %d %s, want 403 TENANT_NOT_FOUND", deletion, got.status, got.body)
	}
}

func TestTenantDeletionOfAGoneTeamDoesNotTellAStrangerTheTeamExisted(t *testing.T) {
	router := goneTeamRouter(t)
	goneTeamSeed(t)
	deletion := "/api/v1/tenants/" + goneTeam + "/deletion"
	never := "/api/v1/tenants/tn-gone-team-never-existed/deletion"

	// The refusal of a team that never existed, which the stranger must not tell apart from it.
	want := askGoneTeam(t, router, http.MethodGet, never, "stranger-token")
	if want.status != http.StatusForbidden || want.code != "TENANT_NOT_FOUND" {
		t.Fatalf("GET %s answered the stranger %d %s, want 403 TENANT_NOT_FOUND", never, want.status, want.body)
	}

	if got := askGoneTeam(t, router, http.MethodDelete, "/api/v1/tenants/"+goneTeam, "owner-token"); got.status != http.StatusAccepted {
		t.Fatalf("the owner's DELETE answered %d %s, want 202", got.status, got.body)
	}
	if got := askGoneTeam(t, router, http.MethodGet, deletion, "stranger-token"); got != want {
		t.Fatalf("during the grace period GET %s answered the stranger %d %s, want what a team that never existed answers: %d %s",
			deletion, got.status, got.body, want.status, want.body)
	}
	purgeGoneTeam(t)
	if got := askGoneTeam(t, router, http.MethodGet, deletion, "stranger-token"); got != want {
		t.Fatalf("once the team is gone GET %s answered the stranger %d %s, want what a team that never existed answers: %d %s",
			deletion, got.status, got.body, want.status, want.body)
	}
}
