// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"io"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/teams"
	"github.com/getloopscale/loop-runtime/api/internal/teams/teamshttp"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// Invites to a team for an address with no user yet (migration 000097,
// getloopscale/loop-console#880), through the real store on the request pool, as
// cmd/setup_server.go wires it: row level security keeps each request to its tenant.

const (
	inviteOwner = "inv-uid"
	inviteAcct  = "acct-inv"
	inviteTn1   = "tn-inv-a"
	inviteTn2   = "tn-inv-b"
)

func inviteFixture(t *testing.T) (*store.PostgresTeamStore, *store.PostgresPlanUsageStore) {
	t.Helper()
	_, std := projectCapStore(t)
	projectCapSeed(t, std, inviteOwner, inviteAcct, inviteTn1, inviteTn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, std, inviteOwner) })
	pool := scopedRequestPool(t)
	return &store.PostgresTeamStore{DB: pool}, store.NewPostgresPlanUsageStore(pool.Pool)
}

// execAsSchemaOwnerScan reads one value as the schema's owner, outside any tenant scope
// (the owner's maintenance view, bypassing the forced row level security is not possible,
// so the scope is set to the tenant named by the first argument).
func execAsSchemaOwnerScan(t *testing.T, query, tenant string, dest any) error {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL())
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
		return err
	}
	return tx.QueryRow(ctx, query, tenant).Scan(dest)
}

// execInTenant runs one statement as the schema's owner under tenant's row level security
// scope (the table forces it on its owner too), and fails the test when it touches no row.
func execInTenant(t *testing.T, tenant, query string, args ...any) error {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL())
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		t.Fatalf("%q touched no row", query)
	}
	return tx.Commit(ctx)
}

func seats(t *testing.T, usage *store.PostgresPlanUsageStore, tenant string) int {
	t.Helper()
	n, err := usage.Seats(context.Background(), tenant)
	if err != nil {
		t.Fatalf("seats of %s: %v", tenant, err)
	}
	return n
}

func invite(t *testing.T, teams *store.PostgresTeamStore, tenant, email, role string) string {
	t.Helper()
	inv, err := teams.InviteMember(asTenant(tenant), tenant, email, role, inviteOwner, time.Now().Add(teamshttp.InviteLifetime), nil)
	if err != nil {
		t.Fatalf("invite %s to %s: %v", email, tenant, err)
	}
	return inv.ID
}

// The members route invites an address with no user (202), lists the invite, and the
// invite holds a seat until it is revoked.
func TestTheMembersRouteInvitesAnAddressWithNoUser(t *testing.T) {
	teams, usage := inviteFixture(t)
	h := teamshttp.NewTeamHandler(teams).WithInvites(teams)
	caller := &auth.UserContext{UserID: inviteOwner, TenantID: inviteTn1, Role: "owner"}
	before := seats(t, usage, inviteTn1)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/members", bytes.NewBufferString(`{"email":"New.Person@Example.com","role":"member"}`))
	req = routestest.WithAuth(req.WithContext(asTenant(inviteTn1)), caller)
	w := httptest.NewRecorder()
	h.Add(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d %s", w.Code, w.Body.String())
	}
	var answer struct {
		InviteID string `json:"invite_id"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Email != "new.person@example.com" {
		t.Fatalf("answer %s: %v", w.Body.String(), err)
	}
	if got := seats(t, usage, inviteTn1); got != before+1 {
		t.Fatalf("seats = %d, want %d: a pending invite holds a seat", got, before+1)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/teams/members", nil)
	req = routestest.WithAuth(req.WithContext(asTenant(inviteTn1)), caller)
	w = httptest.NewRecorder()
	h.List(w, req)
	if !strings.Contains(w.Body.String(), `"email":"new.person@example.com"`) || !strings.Contains(w.Body.String(), `"expired":false`) {
		t.Fatalf("the list must show the pending invite: %s", w.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/teams/invites/"+answer.InviteID, nil)
	req = routestest.WithChiParam(routestest.WithAuth(req.WithContext(asTenant(inviteTn1)), caller), "inviteID", answer.InviteID)
	w = httptest.NewRecorder()
	h.RevokeInvite(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoke: want 204, got %d %s", w.Code, w.Body.String())
	}
	if got := seats(t, usage, inviteTn1); got != before {
		t.Fatalf("seats after the revoke = %d, want %d", got, before)
	}
}

// Inviting an address again refreshes its one pending invite.
func TestInvitingAnAddressAgainRefreshesItsInvite(t *testing.T) {
	teams, usage := inviteFixture(t)
	first := invite(t, teams, inviteTn1, "again@example.com", "member")
	second := invite(t, teams, inviteTn1, "again@example.com", "admin")

	if first != second {
		t.Fatalf("a second invite to the same address made a new one (%s, %s)", first, second)
	}
	invites, err := teams.ListInvites(asTenant(inviteTn1), inviteTn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(invites) != 1 || invites[0].Role != "admin" {
		t.Fatalf("invites = %+v, want one, with the new role", invites)
	}
	if got := seats(t, usage, inviteTn1); got != 1 {
		t.Fatalf("seats = %d, want 1", got)
	}
}

// An expired invite holds no seat but stays listed, marked expired, so it can be revoked or
// sent again; an accepted one holds no seat and is not listed.
func TestOnlyAPendingUnexpiredInviteHoldsASeat(t *testing.T) {
	teams, usage := inviteFixture(t)
	invite(t, teams, inviteTn1, "expired@example.com", "member")
	invite(t, teams, inviteTn1, "accepted@example.com", "member")
	if err := execInTenant(t, inviteTn1, `UPDATE team_invites SET created_at = now() - interval '8 days', expires_at = now() - interval '1 day'
		WHERE tenant_id = $1 AND email = 'expired@example.com'`, inviteTn1); err != nil {
		t.Fatal(err)
	}
	if err := execInTenant(t, inviteTn1, `UPDATE team_invites SET accepted_at = now(), accepted_by = 'someone'
		WHERE tenant_id = $1 AND email = 'accepted@example.com'`, inviteTn1); err != nil {
		t.Fatal(err)
	}

	if got := seats(t, usage, inviteTn1); got != 0 {
		t.Fatalf("seats = %d, want 0", got)
	}
	invites, err := teams.ListInvites(asTenant(inviteTn1), inviteTn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(invites) != 1 || invites[0].Email != "expired@example.com" || !invites[0].Expired {
		t.Fatalf("invites = %+v, want only the expired one, marked expired", invites)
	}
	// The accepted invite leaves room for a new pending one to the same address.
	invite(t, teams, inviteTn1, "accepted@example.com", "member")
	if got := seats(t, usage, inviteTn1); got != 1 {
		t.Fatalf("seats = %d, want 1", got)
	}
}

// Another team of the same Account neither sees, revokes nor counts the invite.
func TestAnInviteStaysInItsTeam(t *testing.T) {
	teams, usage := inviteFixture(t)
	id := invite(t, teams, inviteTn1, "mine@example.com", "member")

	invites, err := teams.ListInvites(asTenant(inviteTn2), inviteTn2)
	if err != nil {
		t.Fatal(err)
	}
	if len(invites) != 0 {
		t.Fatalf("the other team sees %+v", invites)
	}
	if revoked, err := teams.RevokeInvite(asTenant(inviteTn2), inviteTn2, id); err != nil || revoked {
		t.Fatalf("the other team revoked the invite: (%v, %v)", revoked, err)
	}
	// Under the other team's scope, naming this team's id still reaches no row.
	if revoked, err := teams.RevokeInvite(asTenant(inviteTn2), inviteTn1, id); err != nil || revoked {
		t.Fatalf("a request scoped to the other team revoked the invite: (%v, %v)", revoked, err)
	}
	if got := seats(t, usage, inviteTn2); got != 0 {
		t.Fatalf("the other team's seats = %d, want 0", got)
	}
	if got := seats(t, usage, inviteTn1); got != 1 {
		t.Fatalf("seats = %d, want 1", got)
	}
}

// seatLimited is the members route as cmd/setup_server.go wires it: the real store, and the
// real plan limiter holding the team to its plan's seats (starter: 3).
func seatLimited(t *testing.T, teamStore *store.PostgresTeamStore) *teamshttp.TeamHandler {
	t.Helper()
	limiter := enforcement.NewPlanLimiter(store.NewPlanLimitsStore(&loopruntimedb.PgxAdapter{Pool: workerPool(t)}, testStanding), slog.New(slog.NewTextHandler(io.Discard, nil)))
	check := func(ctx context.Context, tenantID string, inUse int) (enforcement.LimitResult, error) {
		return limiter.CheckUsage(ctx, tenantID, "seats", func(context.Context, string) (int, error) { return inUse, nil })
	}
	return teamshttp.NewTeamHandler(teamStore).WithInvites(teamStore).WithSeatLimit(check, "https://app.example.test/billing")
}

func postAs(t *testing.T, h *teamshttp.TeamHandler, tenant, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/members", bytes.NewBufferString(body))
	req = routestest.WithAuth(req.WithContext(asTenant(tenant)), &auth.UserContext{UserID: inviteOwner, TenantID: tenant, Role: "owner"})
	w := httptest.NewRecorder()
	h.Add(w, req)
	return w
}

// fullTeam fills the starter team's three seats: the owner and two pending invites.
func fullTeam(t *testing.T, teamStore *store.PostgresTeamStore) {
	t.Helper()
	if err := execInTenant(t, inviteTn1, `INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`, inviteTn1, inviteOwner); err != nil {
		t.Fatal(err)
	}
	invite(t, teamStore, inviteTn1, "second@example.com", "member")
	invite(t, teamStore, inviteTn1, "third@example.com", "member")
}

// At the plan's seat limit a new invite is refused with the limit as max; refreshing an
// invite, and adding the person an invite was for, take no new seat and pass.
func TestTheSeatLimitCountsInvitesAndLetsAnInviteBeRefreshedOrUsed(t *testing.T) {
	teamStore, usage := inviteFixture(t)
	h := seatLimited(t, teamStore)
	fullTeam(t, teamStore)

	w := postAs(t, h, inviteTn1, `{"email":"fourth@example.com","role":"member"}`)
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("a fourth seat: want 402, got %d %s", w.Code, w.Body.String())
	}
	var refusal struct {
		Code string `json:"code"`
		Max  int    `json:"max"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Code != "PLAN_LIMIT_EXCEEDED" || refusal.Max != 3 {
		t.Fatalf("refusal = %+v (%v); want PLAN_LIMIT_EXCEEDED with max 3", refusal, err)
	}

	if w := postAs(t, h, inviteTn1, `{"email":"second@example.com","role":"admin"}`); w.Code != http.StatusAccepted {
		t.Fatalf("refreshing an invite at the limit: want 202, got %d %s", w.Code, w.Body.String())
	}

	// The person the third invite was for signs up; adding them by username takes the
	// invite's seat.
	const third = "inv-uid-third"
	removeThird := func() {
		// tenant_members forces row level security; the worker's policy reaches every team.
		if _, err := workerPool(t).Exec(context.Background(), `DELETE FROM tenant_members WHERE user_id = $1`, third); err != nil {
			t.Errorf("cleanup membership: %v", err)
		}
		if err := execAsSchemaOwner(t, `DELETE FROM users WHERE id = $1`, third); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	}
	removeThird()
	t.Cleanup(removeThird)
	if err := execAsSchemaOwner(t, `INSERT INTO users (id, email, display_name, username) VALUES ($1, 'Third@Example.com', 'T', $1)`, third); err != nil {
		t.Fatal(err)
	}
	if w := postAs(t, h, inviteTn1, `{"username":"`+third+`","role":"member"}`); w.Code != http.StatusCreated {
		t.Fatalf("adding the invited person at the limit: want 201, got %d %s", w.Code, w.Body.String())
	}
	if got := seats(t, usage, inviteTn1); got != 3 {
		t.Fatalf("seats = %d, want 3: the member took the invite's seat", got)
	}
	invites, err := teamStore.ListInvites(asTenant(inviteTn1), inviteTn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(invites) != 1 || invites[0].Email != "second@example.com" {
		t.Fatalf("invites = %+v; want only the refreshed one", invites)
	}
}

// The person an invite is for signs in, and loop-console accepts the invite, while the
// team invites the same address again. Both lock the invite's row: the refresh waits for
// the acceptance, sees the address is now a member's, and takes no second seat. The
// acceptance here is the console's transaction (lock the pending invite, write the member,
// mark the invite accepted), held open until the refresh is waiting on it.
func TestARefreshRacingTheAcceptanceOfItsInviteTakesNoSecondSeat(t *testing.T) {
	teamStore, usage := inviteFixture(t)
	h := seatLimited(t, teamStore)
	fullTeam(t, teamStore)
	const third = "inv-uid-third-race"
	t.Cleanup(func() {
		if _, err := workerPool(t).Exec(context.Background(), `DELETE FROM tenant_members WHERE user_id = $1`, third); err != nil {
			t.Errorf("cleanup membership: %v", err)
		}
		if err := execAsSchemaOwner(t, `DELETE FROM users WHERE id = $1`, third); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})

	ctx := context.Background()
	owner, err := pgxpool.New(ctx, dbURL())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	accept, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = accept.Rollback(ctx) }()
	var inviteID string
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`SELECT set_config('app.tenant_id', $1, true)`, []any{inviteTn1}},
		{`INSERT INTO users (id, email, display_name, username) VALUES ($1, 'third@example.com', 'T', $1)`, []any{third}},
		{`INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'member')`, []any{inviteTn1, third}},
	} {
		if _, err := accept.Exec(ctx, step.query, step.args...); err != nil {
			t.Fatalf("acceptance: %v", err)
		}
	}
	if err := accept.QueryRow(ctx, `SELECT id::text FROM team_invites
		WHERE tenant_id = $1 AND email = 'third@example.com' AND accepted_at IS NULL FOR UPDATE`, inviteTn1).Scan(&inviteID); err != nil {
		t.Fatalf("acceptance: lock the invite: %v", err)
	}
	if _, err := accept.Exec(ctx, `UPDATE team_invites SET accepted_at = now(), accepted_by = $2 WHERE id = $1`, inviteID, third); err != nil {
		t.Fatalf("acceptance: %v", err)
	}
	var acceptPID int
	if err := accept.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&acceptPID); err != nil {
		t.Fatal(err)
	}

	refreshed := make(chan *httptest.ResponseRecorder, 1)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/members", bytes.NewBufferString(`{"email":"third@example.com","role":"member"}`))
	req = routestest.WithAuth(req.WithContext(asTenant(inviteTn1)), &auth.UserContext{UserID: inviteOwner, TenantID: inviteTn1, Role: "owner"})
	go func() {
		w := httptest.NewRecorder()
		h.Add(w, req)
		refreshed <- w
	}()

	// The refresh is waiting on the acceptance's row lock: blocked by that transaction.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)) AND query ILIKE '%team_invites%'`, acceptPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh never waited on the invite the acceptance holds")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := accept.Commit(ctx); err != nil {
		t.Fatalf("acceptance: commit: %v", err)
	}

	w := <-refreshed
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "ALREADY_MEMBER") {
		t.Fatalf("refreshing an invite just accepted: want 409 ALREADY_MEMBER, got %d %s", w.Code, w.Body.String())
	}
	if got := seats(t, usage, inviteTn1); got != 3 {
		t.Fatalf("seats = %d, want 3: the member holds the invite's seat", got)
	}
	invites, err := teamStore.ListInvites(asTenant(inviteTn1), inviteTn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(invites) != 1 || invites[0].Email != "second@example.com" {
		t.Fatalf("invites = %+v; want only second@example.com pending", invites)
	}
}

// Two requests racing for the last seat: one gets it, the other the plan limit. The seat
// check runs between the count and the write, and here it waits for the other request to
// reach it too (up to half a second): without the team's seat lock both would count the
// same free seat and both write.
func TestTwoInvitesRacingForTheLastSeatTakeItOnce(t *testing.T) {
	_, usage := inviteFixture(t)
	teamStore := &store.PostgresTeamStore{DB: tenantScopedRequestPool(t, 4)}
	if err := execInTenant(t, inviteTn1, `INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`, inviteTn1, inviteOwner); err != nil {
		t.Fatal(err)
	}
	invite(t, teamStore, inviteTn1, "second@example.com", "member")

	limited := seatLimited(t, teamStore)
	limiter := enforcement.NewPlanLimiter(store.NewPlanLimitsStore(&loopruntimedb.PgxAdapter{Pool: workerPool(t)}, testStanding), slog.New(slog.NewTextHandler(io.Discard, nil)))
	seatOf := func(ctx context.Context, tenantID string, inUse int) (enforcement.LimitResult, error) {
		return limiter.CheckUsage(ctx, tenantID, "seats", func(context.Context, string) (int, error) { return inUse, nil })
	}
	arrived := make(chan struct{}, 2)
	var check teams.SeatCheck = func(ctx context.Context, tenantID string, inUse int) (enforcement.LimitResult, error) {
		arrived <- struct{}{}
		deadline := time.After(500 * time.Millisecond)
		for len(arrived) < 2 {
			select {
			case <-deadline:
				return seatOf(ctx, tenantID, inUse)
			case <-time.After(5 * time.Millisecond):
			}
		}
		return seatOf(ctx, tenantID, inUse)
	}
	h := limited.WithSeatLimit(check, "https://app.example.test/billing")

	caller := &auth.UserContext{UserID: inviteOwner, TenantID: inviteTn1, Role: "owner"}
	codes := make(chan int, 2)
	for _, email := range []string{"ana@example.com", "bob@example.com"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/members", bytes.NewBufferString(`{"email":"`+email+`","role":"member"}`))
		req = routestest.WithAuth(req.WithContext(asTenant(inviteTn1)), caller)
		go func(req *http.Request) {
			w := httptest.NewRecorder()
			h.Add(w, req)
			codes <- w.Code
		}(req)
	}
	got := map[int]int{<-codes: 1}
	got[<-codes]++
	if got[http.StatusAccepted] != 1 || got[http.StatusPaymentRequired] != 1 {
		t.Fatalf("answers = %v; want one 202 and one 402", got)
	}
	if n := seats(t, usage, inviteTn1); n != 3 {
		t.Fatalf("seats = %d, want 3", n)
	}
}

// Evicting a team with invites, as the cross-tenant worker does, removes them by the
// foreign key's cascade though the worker holds no privilege on the table.
func TestEvictingATeamRemovesItsInvites(t *testing.T) {
	teamStore, _ := inviteFixture(t)
	invite(t, teamStore, inviteTn2, "evicted@example.com", "member")

	if _, err := workerPool(t).Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, inviteTn2); err != nil {
		t.Fatalf("evict the team: %v", err)
	}
	var left int
	if err := execAsSchemaOwnerScan(t, `SELECT count(*) FROM team_invites WHERE tenant_id = $1`, inviteTn2, &left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d invites outlived their team", left)
	}
}

// The table refuses an address in a form the readers would not match, and an invite with
// half an acceptance.
func TestTeamInvitesRefuseWhatNoReaderHandles(t *testing.T) {
	inviteFixture(t)
	if err := execInTenant(t, inviteTn1, `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at) VALUES ($1, 'ok@example.com', 'member', 'x', now() + interval '1 day')`, inviteTn1); err != nil {
		t.Fatalf("a well-formed invite was refused: %v", err)
	}
	for name, insert := range map[string]string{
		"uppercase address":   `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at) VALUES ($1, 'Upper@Example.com', 'member', 'x', now() + interval '1 day')`,
		"padded address":      `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at) VALUES ($1, ' pad@example.com', 'member', 'x', now() + interval '1 day')`,
		"owner role":          `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at) VALUES ($1, 'o@example.com', 'owner', 'x', now() + interval '1 day')`,
		"expired at creation": `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at) VALUES ($1, 'e@example.com', 'member', 'x', now() - interval '1 day')`,
		"half accepted":       `INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at, accepted_at) VALUES ($1, 'h@example.com', 'member', 'x', now() + interval '1 day', now())`,
	} {
		err := execInTenant(t, inviteTn1, insert, inviteTn1)
		if err == nil || !strings.Contains(err.Error(), "check constraint") {
			t.Errorf("%s: want a check constraint violation, got %v", name, err)
		}
	}
}

// The migration reverts and applies, and leaves each role exactly the privileges it needs:
// the request role and loop_console read and write, the cross-tenant worker nothing.
func TestTeamInvitesMigrationRevertsAndApplies(t *testing.T) {
	inviteFixture(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, migrationStatements(t, "000097_team_invites.down.sql")); err != nil {
		t.Fatalf("down: %v", err)
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('team_invites') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("the table is still there after the down migration (%v)", err)
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000097_team_invites.up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	for role, want := range map[string]string{
		"loop_runtime_worker": "",
		"loop_runtime_api":    "SELECT,INSERT,UPDATE,DELETE",
		"loop_console":        "SELECT,INSERT,UPDATE,DELETE",
	} {
		var held []string
		for _, privilege := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
			var has bool
			if err := tx.QueryRow(ctx, `SELECT has_table_privilege($1, 'team_invites', $2)`, role, privilege).Scan(&has); err != nil {
				t.Fatalf("%s: %v", role, err)
			}
			if has {
				held = append(held, privilege)
			}
		}
		if got := strings.Join(held, ","); got != want {
			t.Errorf("%s holds %q on team_invites, want %q", role, got, want)
		}
	}
	var forced bool
	if err := tx.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = 'team_invites'::regclass`).Scan(&forced); err != nil || !forced {
		t.Fatalf("row level security must be forced on team_invites (%v)", err)
	}
}
