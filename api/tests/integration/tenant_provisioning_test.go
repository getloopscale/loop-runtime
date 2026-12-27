// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
)

// POST /internal/v1/tenants is how the console creates a customer tenant: the placement
// engine picks the cell under the placement lock, and the tenant, its owner and the
// account's subscription are written in that transaction (#980). These tests run it
// against the migrated schema on the cross-tenant pool, as main wires it, with two
// connected cells that hold no tenant of their own.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run TenantProvisioning -v
const (
	provisioningCellA = "cell-itprov-a"
	provisioningCellB = "cell-itprov-b"
)

type provisioningOwner struct {
	userID, accountID string
}

// acceptedTenantCRs stands in for the Tenant CR manager: these suites prove what the
// database holds, and the CR a signup creates is proved on an API server
// (api/internal/k8s/tenancy, TestTenantCellOnAnAPIServer).
type acceptedTenantCRs struct{}

func (acceptedTenantCRs) EnsureTenant(context.Context, string, ports.TenantCRSpec) error { return nil }

func provisioningHandler(t *testing.T) *tenantprovisioning.Handler {
	t.Helper()
	worker := &db.PgxAdapter{Pool: workerPool(t)}
	router, err := placement.NewStaticRouter([]placement.CellConfig{{CellID: provisioningCellA, Delivery: placement.DeliveryGitOps}, {CellID: provisioningCellB, Delivery: placement.DeliveryGitOps}})
	if err != nil {
		t.Fatalf("static router: %v", err)
	}
	engine := placement.NewRoundRobinEngine(router, &store.PostgresCellStore{DB: worker}, 0).
		WithSerializer(placement.NewAdvisoryLockSerializer(worker.Pool))
	return tenantprovisioning.NewHandler(&store.PostgresTenantProvisioningStore{DB: worker}, engine,
		acceptedTenantCRs{}, nil, placement.IsUnavailable, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// provisioningOwnerFixture creates a user and the account it owns, the rows the console
// writes before it asks for a tenant, and removes everything the test wrote afterwards.
func provisioningOwnerFixture(t *testing.T, seed *sql.DB, userID string) provisioningOwner {
	t.Helper()
	owner := provisioningOwner{userID: userID, accountID: "acct-" + userID}
	provisioningCleanup(t, seed, owner)
	t.Cleanup(func() { provisioningCleanup(t, seed, owner) })
	if _, err := seed.Exec(`INSERT INTO users (id, email, display_name, username) VALUES ($1, $2, $1, $1)`,
		userID, userID+"@e2e.test"); err != nil {
		t.Fatalf("fixture user: %v", err)
	}
	if err := execAsAccountsOwner(context.Background(),
		`INSERT INTO accounts (id, display_name, plan, owner_id) VALUES ($1, $2, 'starter', $2)`,
		owner.accountID, userID); err != nil {
		t.Fatalf("fixture account: %v", err)
	}
	return owner
}

func provisioningCleanup(t *testing.T, seed *sql.DB, owner provisioningOwner) {
	t.Helper()
	for _, s := range []string{
		`DELETE FROM subscriptions WHERE account_id IN (SELECT id FROM accounts WHERE owner_id = $1)`,
		`DELETE FROM tenant_members WHERE user_id = $1`,
		`DELETE FROM tenants WHERE owner_id = $1`,
	} {
		if _, err := seed.Exec(s, owner.userID); err != nil {
			t.Fatalf("cleanup %q: %v", s, err)
		}
	}
	if err := execAsAccountsOwner(context.Background(), `DELETE FROM accounts WHERE owner_id = $1`, owner.userID); err != nil {
		t.Fatalf("cleanup accounts: %v", err)
	}
	if _, err := seed.Exec(`DELETE FROM users WHERE id = $1`, owner.userID); err != nil {
		t.Fatalf("cleanup users: %v", err)
	}
}

func postTenant(t *testing.T, h http.Handler, body map[string]any) (*httptest.ResponseRecorder, tenantprovisioning.Tenant) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tenantprovisioning.Route, bytes.NewReader(raw)))
	var tenant tenantprovisioning.Tenant
	_ = json.Unmarshal(rec.Body.Bytes(), &tenant)
	return rec, tenant
}

func signupBody(owner provisioningOwner, tenantID, slug string) map[string]any {
	return map[string]any{
		"tenant_id": tenantID, "slug": slug, "display_name": slug,
		"owner_id": owner.userID, "account_id": owner.accountID,
		"first_team_of_owner": true, "subscription_plan": "starter",
	}
}

// The defect of #980: every signup landed on the column default, cell-0. Two signups with
// two empty connected cells now land one on each.
func TestTenantProvisioningPlacesTwoSignupsOnTwoCells(t *testing.T) {
	seed := openSeed(t)
	first := provisioningOwnerFixture(t, seed, "itprov-signup-1")
	second := provisioningOwnerFixture(t, seed, "itprov-signup-2")
	h := provisioningHandler(t)

	recA, a := postTenant(t, h, signupBody(first, "tn-itprov-signup-1", "itprov-signup-1"))
	recB, b := postTenant(t, h, signupBody(second, "tn-itprov-signup-2", "itprov-signup-2"))

	if recA.Code != http.StatusCreated || recB.Code != http.StatusCreated {
		t.Fatalf("signups = %d %s / %d %s, want 201 twice", recA.Code, recA.Body, recB.Code, recB.Body)
	}
	if a.CellID == b.CellID {
		t.Fatalf("both signups landed on %s; with two empty cells they must land one per cell", a.CellID)
	}
	for _, got := range []tenantprovisioning.Tenant{a, b} {
		var cell, role, plan string
		if err := seed.QueryRow(`SELECT t.cell_id, tm.role, s.plan
		   FROM tenants t
		   JOIN tenant_members tm ON tm.tenant_id = t.id AND tm.user_id = t.owner_id
		   JOIN subscriptions s ON s.account_id = t.account_id
		  WHERE t.id = $1`, got.TenantID).Scan(&cell, &role, &plan); err != nil {
			t.Fatalf("read tenant %s: %v", got.TenantID, err)
		}
		if cell != got.CellID || role != "owner" || plan != "starter" || !got.Created || got.Role != "owner" {
			t.Errorf("tenant %s: stored cell=%q role=%q plan=%q, answered %+v", got.TenantID, cell, role, plan, got)
		}
	}
}

// A user who already belongs to a team gets that team on a second signup, and no second
// tenant is created: two logins racing on a new user end with one tenant.
func TestTenantProvisioningAnswersTheTeamAnOwnerAlreadyHas(t *testing.T) {
	seed := openSeed(t)
	owner := provisioningOwnerFixture(t, seed, "itprov-again")
	h := provisioningHandler(t)

	rec, first := postTenant(t, h, signupBody(owner, "tn-itprov-again-1", "itprov-again"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("first signup = %d %s", rec.Code, rec.Body)
	}
	rec, again := postTenant(t, h, signupBody(owner, "tn-itprov-again-2", "itprov-again"))
	if rec.Code != http.StatusOK || again.TenantID != first.TenantID || again.Created || again.CellID != first.CellID {
		t.Fatalf("second signup = %d %+v, want 200 with %s on %s", rec.Code, again, first.TenantID, first.CellID)
	}
	var tenants int
	if err := seed.QueryRow(`SELECT count(*) FROM tenants WHERE owner_id = $1`, owner.userID).Scan(&tenants); err != nil {
		t.Fatalf("count tenants: %v", err)
	}
	if tenants != 1 {
		t.Fatalf("the owner has %d tenants, want 1", tenants)
	}
}

// A retried request (same tenant id) answers the tenant it created, on the same cell.
func TestTenantProvisioningReplaysTheSameTenantID(t *testing.T) {
	seed := openSeed(t)
	owner := provisioningOwnerFixture(t, seed, "itprov-replay")
	h := provisioningHandler(t)
	body := signupBody(owner, "tn-itprov-replay", "itprov-replay")
	body["first_team_of_owner"] = false

	rec, first := postTenant(t, h, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first = %d %s", rec.Code, rec.Body)
	}
	rec, replay := postTenant(t, h, body)
	if rec.Code != http.StatusOK || replay.TenantID != first.TenantID || replay.CellID != first.CellID || replay.Created {
		t.Fatalf("replay = %d %+v, want 200 with %+v", rec.Code, replay, first)
	}
}

// A tenant id another owner holds is refused, never handed over.
func TestTenantProvisioningRefusesATenantIDAnotherOwnerHolds(t *testing.T) {
	seed := openSeed(t)
	holder := provisioningOwnerFixture(t, seed, "itprov-holder")
	other := provisioningOwnerFixture(t, seed, "itprov-other")
	h := provisioningHandler(t)

	if rec, _ := postTenant(t, h, signupBody(holder, "tn-itprov-held", "itprov-held")); rec.Code != http.StatusCreated {
		t.Fatalf("holder = %d %s", rec.Code, rec.Body)
	}
	rec, _ := postTenant(t, h, signupBody(other, "tn-itprov-held", "itprov-other"))
	if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte("tenant_id_taken")) {
		t.Fatalf("other owner = %d %s, want 409 tenant_id_taken", rec.Code, rec.Body)
	}
}

// Team creation passes the account's limit: once the account has that many tenants the
// request is refused with the limit and the count, and nothing is written.
func TestTenantProvisioningRefusesPastTheAccountLimit(t *testing.T) {
	seed := openSeed(t)
	owner := provisioningOwnerFixture(t, seed, "itprov-limit")
	h := provisioningHandler(t)
	if rec, _ := postTenant(t, h, signupBody(owner, "tn-itprov-limit-1", "itprov-limit")); rec.Code != http.StatusCreated {
		t.Fatalf("signup = %d %s", rec.Code, rec.Body)
	}

	rec, _ := postTenant(t, h, map[string]any{
		"tenant_id": "tn-itprov-limit-2", "slug": "itprov-limit-team", "display_name": "Team",
		"owner_id": owner.userID, "account_id": owner.accountID, "account_tenant_limit": 1,
	})

	var refusal struct {
		Code    string `json:"code"`
		Limit   int    `json:"limit"`
		Current int    `json:"current"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &refusal)
	if rec.Code != http.StatusConflict || refusal.Code != "tenant_limit_reached" || refusal.Limit != 1 || refusal.Current != 1 {
		t.Fatalf("past the limit = %d %s, want 409 tenant_limit_reached limit 1 current 1", rec.Code, rec.Body)
	}
	var exists bool
	if err := seed.QueryRow(`SELECT EXISTS (SELECT 1 FROM tenants WHERE id = 'tn-itprov-limit-2')`).Scan(&exists); err != nil {
		t.Fatalf("read: %v", err)
	}
	if exists {
		t.Fatal("the refused tenant was written")
	}
}

// A slug another tenant holds gets the tenant id's random part appended, as signup did.
func TestTenantProvisioningSuffixesATakenSlug(t *testing.T) {
	seed := openSeed(t)
	first := provisioningOwnerFixture(t, seed, "itprov-slug-1")
	second := provisioningOwnerFixture(t, seed, "itprov-slug-2")
	h := provisioningHandler(t)
	if rec, _ := postTenant(t, h, signupBody(first, "tn-itprov-slug-1", "itprov-shared")); rec.Code != http.StatusCreated {
		t.Fatalf("first = %d %s", rec.Code, rec.Body)
	}

	rec, got := postTenant(t, h, signupBody(second, "tn-0123456789abcdef", "itprov-shared"))

	if rec.Code != http.StatusCreated || got.Slug != "itprov-shared-01234567" {
		t.Fatalf("second = %d %+v, want 201 with slug itprov-shared-01234567", rec.Code, got)
	}
}
