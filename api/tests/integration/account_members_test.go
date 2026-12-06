// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
)

// account_members holds the roles people have on an Account (owner, admin,
// member), above the tenant roles of tenant_members. loop-console reads it to
// decide who may create a tenant under an Account (ADR
// loop-console/docs/adr/2026-12-05-tenant-data-placement-and-accounts.md).
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	LOOP_RUNTIME_OWNER_DATABASE_URL=<loop_runtime> go test ./tests/integration/ -run AccountMember -v

func accountMemberRole(t *testing.T, seed *sql.DB, accountID, userID string) string {
	t.Helper()
	var role string
	err := seed.QueryRow(`SELECT role FROM account_members WHERE account_id = $1 AND user_id = $2`,
		accountID, userID).Scan(&role)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatalf("read account member: %v", err)
	}
	return role
}

func TestBootstrapMakesTheIdentityTheOwnerMemberOfItsAccount(t *testing.T) {
	seed := openSeed(t)
	const userID = "22222222-3333-4444-5555-666666666666"
	bootstrapCleanup(t, seed, userID)
	t.Cleanup(func() { bootstrapCleanup(t, seed, userID) })

	rec, resp := postBootstrap(t, bootstrapHandler(t), map[string]string{
		"admin_user_id": userID, "admin_login": "member-admin", "admin_email": "member-admin@e2e.test",
		"admin_display_name": "Member Admin", "tenant_slug": "member-admin", "plan": "pro",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap = %d %s", rec.Code, rec.Body.String())
	}
	var accountID string
	if err := seed.QueryRow(`SELECT account_id FROM tenants WHERE id = $1`, resp.TenantID).Scan(&accountID); err != nil {
		t.Fatalf("read account: %v", err)
	}

	if role := accountMemberRole(t, seed, accountID, userID); role != "owner" {
		t.Fatalf("account member role = %q; want owner", role)
	}
}

// One Account per user: a user owns at most one Account, also as a member row.
func TestAccountMembersRefuseASecondOwnedAccountForTheSameUser(t *testing.T) {
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "acctm-uid", "acct-acctm", "tn-acctm-a", "tn-acctm-b"
	const other, otherAcct, otn1, otn2 = "acctm-other-uid", "acct-acctm-other", "tn-acctm-o-a", "tn-acctm-o-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	projectCapSeed(t, seed, other, otherAcct, otn1, otn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner); projectCapCleanup(t, seed, other) })
	// Free the other Account's owner seat, so only the user's own owner row
	// can refuse the insert below.
	if err := execAsAccountsOwner(context.Background(),
		`DELETE FROM account_members WHERE account_id = $1`, otherAcct); err != nil {
		t.Fatalf("clear the other owner: %v", err)
	}

	err := execAsAccountsOwner(context.Background(),
		`INSERT INTO account_members (account_id, user_id, role) VALUES ($1, $2, 'owner')`, otherAcct, owner)

	if err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("second owned account = %v; want a unique violation (SQLSTATE 23505)", err)
	}
}

// Every Account gets its owner row when it is created, whoever writes it: the
// fixture inserts the Account as the table owner, the bootstrap test above as
// the cross-tenant worker.
func TestAccountMembersGetTheOwnerOfANewAccount(t *testing.T) {
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "acctm-new-uid", "acct-acctm-new", "tn-acctm-n-a", "tn-acctm-n-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })

	if role := accountMemberRole(t, seed, acct, owner); role != "owner" {
		t.Fatalf("account member role = %q; want owner", role)
	}
}

func TestAccountMembersRefuseASecondOwnerOnTheSameAccount(t *testing.T) {
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "acctm-two-uid", "acct-acctm-two", "tn-acctm-t-a", "tn-acctm-t-b"
	const second = "acctm-two-second-uid"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() {
		_, _ = seed.Exec(`DELETE FROM users WHERE id = $1`, second)
		projectCapCleanup(t, seed, owner)
	})
	if _, err := seed.Exec(`INSERT INTO users (id,email,display_name,username) VALUES ($1,$1||'@e2e.test','S',$1)`, second); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	err := execAsAccountsOwner(context.Background(),
		`INSERT INTO account_members (account_id, user_id, role) VALUES ($1, $2, 'owner')`, acct, second)

	if err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("second owner = %v; want a unique violation (SQLSTATE 23505)", err)
	}
}

func TestAccountMembersRefuseAnUnknownRole(t *testing.T) {
	seed := openSeed(t)
	const owner, acct, tn1, tn2 = "acctm-role-uid", "acct-acctm-role", "tn-acctm-r-a", "tn-acctm-r-b"
	projectCapSeed(t, seed, owner, acct, tn1, tn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })

	err := execAsAccountsOwner(context.Background(),
		`UPDATE account_members SET role = 'billing' WHERE account_id = $1 AND user_id = $2`, acct, owner)

	if err == nil || !strings.Contains(err.Error(), "23514") {
		t.Fatalf("unknown role = %v; want a check violation (SQLSTATE 23514)", err)
	}
}

// The tenants cap per Account decided in the ADR: Starter 1, Pro 3, Team 10.
func TestPlanLimitsCapTheTenantsOfAnAccount(t *testing.T) {
	seed := openSeed(t)
	for plan, want := range map[string]int{"starter": 1, "pro": 3, "team": 10} {
		var hard sql.NullInt64
		if err := seed.QueryRow(`SELECT hard_limit FROM plan_limits WHERE plan = $1 AND metric = 'tenants'`, plan).Scan(&hard); err != nil {
			t.Fatalf("%s tenants limit: %v", plan, err)
		}
		if !hard.Valid || int(hard.Int64) != want {
			t.Errorf("%s tenants limit = %v; want %d", plan, hard, want)
		}
	}
}

// Enterprise Accounts create as many teams as they need, like every other limit of
// that plan: a NULL hard_limit allows any number, while a missing row denies all
// (getloopscale/loop-console#487).
func TestPlanLimitsLeaveTheTenantsOfAnEnterpriseAccountUncapped(t *testing.T) {
	seed := openSeed(t)
	var hard sql.NullInt64
	if err := seed.QueryRow(`SELECT hard_limit FROM plan_limits WHERE plan = 'enterprise' AND metric = 'tenants'`).Scan(&hard); err != nil {
		t.Fatalf("enterprise tenants limit: %v; want a row with no hard limit", err)
	}
	if hard.Valid {
		t.Errorf("enterprise tenants limit = %d; want NULL (no limit)", hard.Int64)
	}
}
