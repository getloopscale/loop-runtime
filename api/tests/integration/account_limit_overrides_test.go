// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/planlimits"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// A limit granted to one Account above its plan (account_limit_overrides, migration 000096,
// getloopscale/loop-console#879), read the way the engine reads it: through the real
// PlanLimitsStore on the cross-tenant worker pool. The overrides are written as the table's
// owner, standing in for loop-console, which holds the write grant.

const (
	overrideOwner = "ovr-uid"
	overrideAcct  = "acct-ovr"
	overrideTn1   = "tn-ovr-a"
	overrideTn2   = "tn-ovr-b"
)

// grantOverride writes an override of the fixture Account, expiring after expiresIn (an
// interval) or never when it is empty.
func grantOverride(t *testing.T, metric string, limit int, expiresIn string) {
	t.Helper()
	expires := "NULL"
	if expiresIn != "" {
		expires = "now() + interval '" + expiresIn + "'"
	}
	if err := execAsAccountsOwner(context.Background(),
		`INSERT INTO account_limit_overrides (account_id, metric, hard_limit, reason, source, granted_by, granted_at, expires_at)
		 VALUES ($1, $2, $3, 'integration test', 'wave:it', 'integration', now() - interval '2 days', `+expires+`)
		 ON CONFLICT (account_id, metric) DO UPDATE SET hard_limit = EXCLUDED.hard_limit, expires_at = EXCLUDED.expires_at`,
		overrideAcct, metric, limit); err != nil {
		t.Fatalf("grant %s override: %v", metric, err)
	}
}

// overrideFixture seeds a starter Account with two tenants and returns the project store
// and the limiter main wires, both over the real schema.
func overrideFixture(t *testing.T) (*store.PostgresProjectStore, *enforcement.PlanLimiter, *store.PlanLimitsStore, *sql.DB) {
	t.Helper()
	projects, std := projectCapStore(t)
	projectCapSeed(t, std, overrideOwner, overrideAcct, overrideTn1, overrideTn2, "starter")
	t.Cleanup(func() { projectCapCleanup(t, std, overrideOwner) })
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)})
	return projects, enforcement.NewPlanLimiter(limits, slog.New(slog.NewTextHandler(io.Discard, nil))), limits, std
}

func TestProjectCapAppliesTheAccountOverride(t *testing.T) {
	projects, _, _, _ := overrideFixture(t)
	grantOverride(t, "projects", 2, "")

	if err := mustCreate(t, projects, overrideTn1, "first", overrideOwner); err != nil {
		t.Fatalf("1st project: %v", err)
	}
	if err := mustCreate(t, projects, overrideTn2, "second", overrideOwner); err != nil {
		t.Fatalf("2nd project, within the override of 2 over starter's 1: %v", err)
	}
	if err := mustCreate(t, projects, overrideTn1, "third", overrideOwner); !isCapError(err) {
		t.Fatalf("3rd project past the override: %v, want PROJECTS_EXCEED_PLAN", err)
	}
}

func TestProjectCapIgnoresAnExpiredOverride(t *testing.T) {
	projects, _, _, _ := overrideFixture(t)
	grantOverride(t, "projects", 2, "1 day")
	if err := execAsAccountsOwner(context.Background(),
		`UPDATE account_limit_overrides SET expires_at = now() - interval '1 second' WHERE account_id = $1`, overrideAcct); err != nil {
		t.Fatal(err)
	}

	if err := mustCreate(t, projects, overrideTn1, "first", overrideOwner); err != nil {
		t.Fatalf("1st project: %v", err)
	}
	if err := mustCreate(t, projects, overrideTn1, "second", overrideOwner); !isCapError(err) {
		t.Fatalf("2nd project under an expired override: %v, want PROJECTS_EXCEED_PLAN at starter's 1", err)
	}
}

// Seats and environments go through CheckLimit, on every tenant of the Account.
func TestPlanLimiterAppliesTheAccountOverrideOnEveryTenantOfTheAccount(t *testing.T) {
	_, limiter, _, _ := overrideFixture(t)
	grantOverride(t, "seats", 4, "")
	grantOverride(t, "environments", 2, "")
	ctx := context.Background()

	for _, tenant := range []string{overrideTn1, overrideTn2} {
		under, err := limiter.CheckLimit(ctx, tenant, "seats", 3)
		if err != nil || !under.Allowed || under.Limit != 4 {
			t.Fatalf("%s: 3 seats under an override of 4: %+v, %v", tenant, under, err)
		}
		at, err := limiter.CheckLimit(ctx, tenant, "seats", 4)
		if err != nil || at.Allowed || at.Limit != 4 {
			t.Fatalf("%s: 4 seats at an override of 4: %+v, %v; want denied with limit 4", tenant, at, err)
		}
		env, err := limiter.CheckLimit(ctx, tenant, "environments", 1)
		if err != nil || !env.Allowed || env.Limit != 2 {
			t.Fatalf("%s: 1 environment under an override of 2: %+v, %v", tenant, env, err)
		}
	}
}

func TestPlanLimiterIgnoresAnOverrideBelowThePlan(t *testing.T) {
	_, limiter, _, _ := overrideFixture(t)
	grantOverride(t, "seats", 1, "")

	got, err := limiter.CheckLimit(context.Background(), overrideTn1, "seats", 2)
	if err != nil || !got.Allowed || got.Limit != 3 {
		t.Fatalf("2 seats with an override of 1 under starter's 3: %+v, %v; want allowed at 3", got, err)
	}
}

// The route the platform services read answers the effective limits.
func TestPlanLimitsRouteAnswersTheEffectiveLimits(t *testing.T) {
	_, _, limits, _ := overrideFixture(t)
	grantOverride(t, "tenants", 2, "")
	grantOverride(t, "seats", 4, "")

	r := chi.NewRouter()
	r.Get(planlimits.Route, planlimits.NewHandler(limits, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/tenants/"+overrideTn2+"/plan-limits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var answer planlimits.Answer
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	for metric, want := range map[string]int64{"tenants": 2, "seats": 4, "projects": 1} {
		if got := answer.Limits[metric].Hard; got == nil || *got != want {
			t.Errorf("%s = %v, want %d", metric, got, want)
		}
	}
}

// The table refuses what no reader handles: another metric, a limit that is not positive,
// an unknown source.
func TestAccountLimitOverridesRefuseWhatNoReaderHandles(t *testing.T) {
	overrideFixture(t)
	for name, values := range map[string]string{
		"metric": `'builds_per_month', 5, 'operator'`,
		"limit":  `'seats', 0, 'operator'`,
		"source": `'seats', 5, 'friend'`,
	} {
		err := execAsAccountsOwner(context.Background(),
			`INSERT INTO account_limit_overrides (account_id, metric, hard_limit, source, reason, granted_by)
			 VALUES ($1, `+values+`, 'r', 'g')`, overrideAcct)
		if err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: %v, want a check violation (SQLSTATE 23514)", name, err)
		}
	}
}

// 000096 reverts and applies again, as the schema's owner, in a transaction rolled back.
func TestAccountLimitOverridesMigrationRevertsAndApplies(t *testing.T) {
	overrideFixture(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, ownerDBURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	exists := func() bool {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('account_limit_overrides') IS NOT NULL`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000096_account_limit_overrides.down.sql")); err != nil {
		t.Fatalf("down: %v", err)
	}
	if exists() {
		t.Fatal("the table is still there after the down migration")
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000096_account_limit_overrides.up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !exists() {
		t.Fatal("the table is missing after the up migration")
	}
	var grants int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.role_table_grants
		WHERE table_name = 'account_limit_overrides' AND grantee = 'loop_runtime_worker' AND privilege_type = 'SELECT'`).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if grants != 1 {
		t.Fatalf("loop_runtime_worker SELECT grants = %d, want 1", grants)
	}
}
