// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

// Immutable versions of a scope's secrets (migration 000114). The store runs on the request
// pool, as loop_runtime_api under the tenant's scope, the way the API serves `loopscale
// secret set`; the worker pool is the role that renders delivery revisions.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

const (
	svTenant  = "tn-secret-versions"
	svOther   = "tn-secret-versions-other"
	svProject = "web"
	svEnv     = "production"
	svApp     = "api"
)

// nonceTransit stands in for OpenBao Transit: per-tenant ciphertext with the "vault:v1:"
// prefix, and, as Transit's, a different ciphertext each time the same value is encrypted.
type nonceTransit struct{ n atomic.Int64 }

func (v *nonceTransit) Encrypt(_ context.Context, tenantID string, plaintext []byte) (string, error) {
	return fmt.Sprintf("vault:v1:%s:%d:%s", tenantID, v.n.Add(1), base64.StdEncoding.EncodeToString(plaintext)), nil
}

func (v *nonceTransit) Decrypt(_ context.Context, tenantID string, ciphertext string) ([]byte, error) {
	parts := strings.SplitN(strings.TrimPrefix(ciphertext, "vault:v1:"), ":", 3)
	if len(parts) != 3 || parts[0] != tenantID {
		return nil, fmt.Errorf("ciphertext of another tenant")
	}
	return base64.StdEncoding.DecodeString(parts[2])
}

type secretVersionsFixture struct {
	secrets *store.PostgresSecretStore // on the request pool
	request *db.PgxAdapter
	worker  *pgxpool.Pool
	admin   *pgxpool.Pool
}

func newSecretVersionsFixture(t *testing.T) secretVersionsFixture {
	t.Helper()
	admin := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM secret_version_entries WHERE tenant_id = ANY($1)`,
			`DELETE FROM secret_versions WHERE tenant_id = ANY($1)`,
			`DELETE FROM secret_version_heads WHERE tenant_id = ANY($1)`,
			`DELETE FROM secrets WHERE tenant_id = ANY($1)`,
		} {
			if _, err := admin.Exec(context.Background(), q, []string{svTenant, svOther}); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	request, err := db.NewPool(context.Background(), dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL"), db.PoolConfig{
		MaxConns: 8, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
		ConnectTimeout: 10 * time.Second, StatementTimeout: "30000", TenantScoped: true,
	})
	if err != nil {
		t.Fatalf("open request pool: %v", err)
	}
	t.Cleanup(request.Close)
	requireCurrentUser(t, request.Pool, "loop_runtime_api")
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	requireCurrentUser(t, worker, "loop_runtime_worker")
	secrets, err := store.NewPostgresSecretStoreWithVault(request, &nonceTransit{}, nil)
	if err != nil {
		t.Fatalf("secret store: %v", err)
	}
	return secretVersionsFixture{secrets: secrets, request: request, worker: worker, admin: admin}
}

func (f secretVersionsFixture) set(t *testing.T, tenant, app, name, value string) {
	t.Helper()
	if _, err := f.secrets.Set(asTenant(tenant), tenant, svProject, svEnv, app, name, []byte(value)); err != nil {
		t.Fatalf("set %s: %v", name, err)
	}
}

func (f secretVersionsFixture) head(t *testing.T, tenant, app string) store.SecretVersion {
	t.Helper()
	v, ok, err := f.secrets.CurrentVersion(asTenant(tenant), tenant, svProject, svEnv, app)
	if err != nil || !ok {
		t.Fatalf("current version of %s/%s: found %v, %v", tenant, app, ok, err)
	}
	return v
}

func (f secretVersionsFixture) read(t *testing.T, tenant, versionID, name string) (string, error) {
	t.Helper()
	plain, err := f.secrets.ReadVersionValue(asTenant(tenant), tenant, versionID, name)
	return string(plain), err
}

// Every change of a scope records a version one higher than the last, holding what the scope
// holds after the change; the versions before it keep what they held.
func TestSecretChangeRecordsANewImmutableVersion(t *testing.T) {
	f := newSecretVersionsFixture(t)
	ctx := asTenant(svTenant)
	if _, ok, err := f.secrets.CurrentVersion(ctx, svTenant, svProject, svEnv, svApp); err != nil || ok {
		t.Fatalf("a scope that never held a secret has a version: found %v, %v", ok, err)
	}

	f.set(t, svTenant, svApp, "DB_URL", "postgres://one")
	v1 := f.head(t, svTenant, svApp)
	f.set(t, svTenant, svApp, "API_KEY", "key-one")
	v2 := f.head(t, svTenant, svApp)
	f.set(t, svTenant, svApp, "DB_URL", "postgres://two")
	v3 := f.head(t, svTenant, svApp)
	deleted, err := f.secrets.Delete(ctx, svTenant, svProject, svEnv, svApp, "API_KEY")
	if err != nil || !deleted {
		t.Fatalf("delete API_KEY: deleted %v, %v", deleted, err)
	}
	v4 := f.head(t, svTenant, svApp)
	deleted, err = f.secrets.Delete(ctx, svTenant, svProject, svEnv, svApp, "API_KEY")
	if err != nil || deleted {
		t.Fatalf("delete of an absent secret: deleted %v, %v; want false and no error", deleted, err)
	}
	if again := f.head(t, svTenant, svApp); again != v4 {
		t.Fatalf("a delete that removed nothing moved the scope from %+v to %+v", v4, again)
	}

	for i, v := range []store.SecretVersion{v1, v2, v3, v4} {
		if v.Number != int64(i+1) {
			t.Errorf("version %d has number %d", i+1, v.Number)
		}
	}
	want := []map[string]string{
		{"DB_URL": "postgres://one"},
		{"DB_URL": "postgres://one", "API_KEY": "key-one"},
		{"DB_URL": "postgres://two", "API_KEY": "key-one"},
		{"DB_URL": "postgres://two"},
	}
	for i, v := range []store.SecretVersion{v1, v2, v3, v4} {
		for _, name := range []string{"DB_URL", "API_KEY"} {
			got, err := f.read(t, svTenant, v.ID, name)
			value, held := want[i][name]
			switch {
			case held && (err != nil || got != value):
				t.Errorf("version %d, %s: %q, %v; want %q", i+1, name, got, err, value)
			case !held && !errors.Is(err, store.ErrSecretNotFound):
				t.Errorf("version %d holds %s (%q, %v); want ErrSecretNotFound", i+1, name, got, err)
			}
		}
	}

	// The scope of the environment (app "") and the app's are versioned apart.
	f.set(t, svTenant, "", "SHARED", "env-wide")
	env := f.head(t, svTenant, "")
	if env.Number != 1 {
		t.Errorf("the environment's scope starts at version %d; want 1", env.Number)
	}
	if got, err := f.read(t, svTenant, env.ID, "DB_URL"); !errors.Is(err, store.ErrSecretNotFound) {
		t.Errorf("the environment's version holds the app's DB_URL (%q, %v); want only its own secrets", got, err)
	}
	if app := f.head(t, svTenant, svApp); app != v4 {
		t.Errorf("a secret of the environment moved the app's scope from %+v to %+v", v4, app)
	}
}

// A version's content never changes once recorded, whoever writes it. The request role holds
// no UPDATE on the entries and UPDATE on the versions only for the revocation; the trigger
// refuses every other write even to the database owner.
func TestSecretVersionContentCannotBeRewritten(t *testing.T) {
	f := newSecretVersionsFixture(t)
	f.set(t, svTenant, svApp, "DB_URL", "postgres://one")
	v1 := f.head(t, svTenant, svApp)
	ctx := asTenant(svTenant)
	refused := func(who string, err error, codes ...string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || !slices.Contains(codes, pgErr.Code) {
			t.Errorf("%s: %v; want SQLSTATE %v", who, err, codes)
		}
	}
	forgeEntry := `UPDATE secret_version_entries SET encrypted_value = 'vault:v1:forged' WHERE version_id = $1`
	_, err := f.request.Exec(ctx, forgeEntry, v1.ID)
	refused("the request role rewrites an entry", err, "42501")
	for _, q := range []string{
		forgeEntry,
		`UPDATE secret_versions SET version = 99 WHERE version_id = $1`,
		`UPDATE secret_versions SET created_at = now() - interval '1 day' WHERE version_id = $1`,
		`UPDATE secret_versions SET created_at = now() - interval '1 day', revoked_at = now() WHERE version_id = $1`,
	} {
		_, err := f.admin.Exec(context.Background(), q, v1.ID)
		refused("the owner: "+q, err, "23514")
	}
	for _, q := range []string{
		`UPDATE secret_versions SET version = 99 WHERE version_id = $1`,
		`UPDATE secret_versions SET created_at = now() - interval '1 day' WHERE version_id = $1`,
	} {
		_, err := f.request.Exec(ctx, q, v1.ID)
		refused("the request role: "+q, err, "23514")
	}
	if got, err := f.read(t, svTenant, v1.ID, "DB_URL"); err != nil || got != "postgres://one" {
		t.Errorf("version 1 holds %q, %v after the refused writes", got, err)
	}
}

// A secret set again reaches no earlier version: the broker keeps serving each version what it
// was recorded with.
func TestPinnedSecretVersionKeepsItsValueAfterAChange(t *testing.T) {
	f := newSecretVersionsFixture(t)
	f.set(t, svTenant, svApp, "DB_URL", "postgres://one")
	pinned := f.head(t, svTenant, svApp)
	f.set(t, svTenant, svApp, "DB_URL", "postgres://two")
	if got, err := f.read(t, svTenant, pinned.ID, "DB_URL"); err != nil || got != "postgres://one" {
		t.Errorf("the pinned version serves %q, %v; want the value it was recorded with", got, err)
	}
	if got, err := f.read(t, svTenant, f.head(t, svTenant, svApp).ID, "DB_URL"); err != nil || got != "postgres://two" {
		t.Errorf("the newest version serves %q, %v; want the new value", got, err)
	}
}

// Revoking the earlier values of a secret stops every read of them, on the same store that
// served them a moment before: nothing between the store and the database keeps them.
func TestRevokedSecretVersionIsNotServed(t *testing.T) {
	f := newSecretVersionsFixture(t)
	ctx := asTenant(svTenant)
	f.set(t, svTenant, svApp, "DB_URL", "leaked")
	v1 := f.head(t, svTenant, svApp)
	f.set(t, svTenant, svApp, "API_KEY", "key-one")
	v2 := f.head(t, svTenant, svApp)
	f.set(t, svTenant, svApp, "DB_URL", "rotated")
	v3 := f.head(t, svTenant, svApp)
	for _, v := range []store.SecretVersion{v1, v2} {
		if got, err := f.read(t, svTenant, v.ID, "DB_URL"); err != nil || got != "leaked" {
			t.Fatalf("before the revocation, version %d serves %q, %v", v.Number, got, err)
		}
	}

	revoked, err := f.secrets.RevokePreviousValues(ctx, svTenant, svProject, svEnv, svApp, "DB_URL")
	if err != nil || revoked != 2 {
		t.Fatalf("revoke the earlier values of DB_URL: %d, %v; want versions 1 and 2", revoked, err)
	}
	// A revoked version serves none of its secrets, the ones never leaked included.
	for v, names := range map[store.SecretVersion][]string{v1: {"DB_URL"}, v2: {"DB_URL", "API_KEY"}} {
		for _, name := range names {
			if got, err := f.read(t, svTenant, v.ID, name); !errors.Is(err, store.ErrSecretVersionRevoked) {
				t.Errorf("after the revocation, version %d serves %s: %q, %v; want ErrSecretVersionRevoked", v.Number, name, got, err)
			}
		}
	}
	if got, err := f.read(t, svTenant, v3.ID, "DB_URL"); err != nil || got != "rotated" {
		t.Errorf("the current version serves %q, %v after revoking the earlier values", got, err)
	}
	if again, err := f.secrets.RevokePreviousValues(ctx, svTenant, svProject, svEnv, svApp, "DB_URL"); err != nil || again != 0 {
		t.Errorf("a repeated revocation revoked %d, %v; want none", again, err)
	}

	// Deleted, every version that held the secret goes, the current one included.
	if _, err := f.secrets.Delete(ctx, svTenant, svProject, svEnv, svApp, "DB_URL"); err != nil {
		t.Fatalf("delete DB_URL: %v", err)
	}
	if revoked, err := f.secrets.RevokePreviousValues(ctx, svTenant, svProject, svEnv, svApp, "DB_URL"); err != nil || revoked != 1 {
		t.Fatalf("revoke a deleted secret: %d, %v; want version 3", revoked, err)
	}
	if got, err := f.read(t, svTenant, v3.ID, "DB_URL"); !errors.Is(err, store.ErrSecretVersionRevoked) {
		t.Errorf("version 3 serves %q, %v after revoking the deleted secret", got, err)
	}
	if got, err := f.read(t, svTenant, f.head(t, svTenant, svApp).ID, "API_KEY"); err != nil || got != "key-one" {
		t.Errorf("the version after the delete serves API_KEY %q, %v; it never held DB_URL and is not revoked", got, err)
	}
}

// A version is the tenant's: another tenant reads nothing of it, not even under its ID.
func TestSecretVersionOfAnotherTenantIsNotRead(t *testing.T) {
	f := newSecretVersionsFixture(t)
	f.set(t, svTenant, svApp, "DB_URL", "mine")
	v := f.head(t, svTenant, svApp)
	if got, err := f.read(t, svOther, v.ID, "DB_URL"); !errors.Is(err, store.ErrSecretNotFound) {
		t.Errorf("another tenant read %q, %v; want ErrSecretNotFound", got, err)
	}
	// Row Level Security, not only the queries' predicates, keeps the rows apart.
	for _, table := range []string{"secret_versions", "secret_version_entries", "secret_version_heads"} {
		var rows int
		if err := f.request.QueryRow(asTenant(svOther), `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, svTenant).Scan(&rows); err != nil || rows != 0 {
			t.Errorf("another tenant's session sees %d rows of %s (%v)", rows, table, err)
		}
	}
	if _, ok, err := f.secrets.CurrentVersion(asTenant(svOther), svTenant, svProject, svEnv, svApp); err != nil || ok {
		t.Errorf("another tenant sees the scope's version: found %v, %v", ok, err)
	}
	if n, err := f.secrets.RevokePreviousValues(asTenant(svOther), svTenant, svProject, svEnv, svApp, "DB_URL"); err == nil && n != 0 {
		t.Errorf("another tenant revoked %d versions", n)
	}
	f.set(t, svTenant, svApp, "DB_URL", "mine-again")
	if got, err := f.read(t, svTenant, v.ID, "DB_URL"); err != nil || got != "mine" {
		t.Errorf("version 1 serves %q, %v; another tenant's call changed it", got, err)
	}
}

// Changes of one scope at the same time get consecutive numbers, and each version holds every
// change committed before it.
func TestConcurrentSecretChangesRecordConsecutiveVersions(t *testing.T) {
	f := newSecretVersionsFixture(t)
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("KEY_%d", i)
			if _, err := f.secrets.Set(asTenant(svTenant), svTenant, svProject, svEnv, svApp, name, []byte(name)); err != nil {
				errs <- fmt.Errorf("set %s: %w", name, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if head := f.head(t, svTenant, svApp); head.Number != writers {
		t.Fatalf("the scope holds version %d after %d changes", head.Number, writers)
	}
	rows, err := f.admin.Query(context.Background(), `
		SELECT v.version, count(e.name) FROM secret_versions v
		JOIN secret_version_entries e ON e.version_id = v.version_id
		WHERE v.tenant_id = $1 AND v.app = $2 GROUP BY v.version ORDER BY v.version`, svTenant, svApp)
	if err != nil {
		t.Fatalf("read the versions: %v", err)
	}
	defer rows.Close()
	want := int64(1)
	for rows.Next() {
		var version, entries int64
		if err := rows.Scan(&version, &entries); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if version != want || entries != want {
			t.Errorf("version %d holds %d secrets; want version %d with %d", version, entries, want, want)
		}
		want++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if want != writers+1 {
		t.Errorf("found %d versions; want %d", want-1, writers)
	}
}

// The worker renders delivery revisions across tenants: it reads which version a scope holds
// and the names in it, and never a ciphertext.
func TestWorkerReadsSecretVersionsWithoutTheirValues(t *testing.T) {
	f := newSecretVersionsFixture(t)
	f.set(t, svTenant, svApp, "DB_URL", "postgres://one")
	v := f.head(t, svTenant, svApp)
	ctx := context.Background()
	var name string
	if err := f.worker.QueryRow(ctx, `SELECT e.name FROM secret_version_heads h
		JOIN secret_versions v ON v.version_id = h.version_id
		JOIN secret_version_entries e ON e.version_id = v.version_id
		WHERE h.tenant_id = $1 AND h.app = $2`, svTenant, svApp).Scan(&name); err != nil || name != "DB_URL" {
		t.Fatalf("the worker reads the version's names: %q, %v", name, err)
	}
	for _, q := range []string{
		`SELECT encrypted_value FROM secret_version_entries WHERE version_id = $1`,
		`INSERT INTO secret_versions (tenant_id, project_id, environment, app, version) VALUES ('x', 'x', 'x', $1::text, 1)`,
	} {
		_, err := f.worker.Exec(ctx, q, v.ID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("worker %s: %v; want insufficient_privilege", q, err)
		}
	}
}

// The scope's current row keeps the shape the cells of the old delivery path read through
// the broker: one row per (tenant, project, environment, app, name), its ID derived from that
// tuple, so the same name in four environments makes four rows (V9 L19) and a second set of
// one is an update of its row.
func TestSecretWriteKeepsOneCurrentRowPerSecret(t *testing.T) {
	f := newSecretVersionsFixture(t)
	ctx := asTenant(svTenant)
	envs := []string{"production", "staging", "j-secrets", "preview"}
	for _, env := range envs {
		created, err := f.secrets.Set(ctx, svTenant, svProject, env, svApp, "DB_PASSWORD", []byte("value-for-"+env))
		if err != nil || !created {
			t.Fatalf("set in %s: created %v, %v", env, created, err)
		}
	}
	created, err := f.secrets.Set(ctx, svTenant, svProject, "production", svApp, "DB_PASSWORD", []byte("v2"))
	if err != nil || created {
		t.Fatalf("second set in production: created %v, %v; want an update", created, err)
	}
	for _, env := range envs {
		var id string
		var rows int
		if err := f.admin.QueryRow(context.Background(), `SELECT min(id), count(*) FROM secrets
			WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND app = $4 AND name = 'DB_PASSWORD'`,
			svTenant, svProject, env, svApp).Scan(&id, &rows); err != nil {
			t.Fatalf("read the row of %s: %v", env, err)
		}
		if want := fmt.Sprintf("sec-%s-%s-%s-%s-DB_PASSWORD", svTenant, svProject, env, svApp); rows != 1 || id != want {
			t.Errorf("%s: %d rows, id %q; want one row %q", env, rows, id, want)
		}
	}
	plain, err := f.secrets.ReadValue(ctx, svTenant, svProject, "production", "DB_PASSWORD")
	if err != nil || string(plain) != "v2" {
		t.Errorf("the current value reads %q, %v; want the second set's", plain, err)
	}
}
