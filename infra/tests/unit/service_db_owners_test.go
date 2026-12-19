// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// RDS rotates the master user's password every 7 days, and a running pod keeps the password it
// read at start (getloopscale/loop-runtime#807). Kratos, Hydra and Gitea therefore connect as
// roles of their own, whose passwords live in the platform secret and do not rotate under them.
// provision-service-db-owner.sql creates such a role and hands it the service's database and
// everything the master user created in it, so the service's own migrations keep working.

// serviceOwner runs provision-service-db-owner.sql the way database-bootstrap does: as the
// master user, connected first to the platform's database and switched to the service's with
// \connect.
func (pg *rolesPostgres) serviceOwner(user, db, role, password string) (string, error) {
	return pg.psql(user, "app", "-v", "service_role="+role, "-v", "service_password="+password,
		"-c", `\connect `+db, "-f", "/tmp/service-owner.sql")
}

// loginAs connects over the container's own address, where the image asks for a password
// (127.0.0.1 and the socket are trusted, so a login there proves nothing about the password).
func (pg *rolesPostgres) loginAs(role, password, db, sql string) (string, error) {
	out, err := exec.Command("docker", "exec", "-e", "PGPASSWORD="+password, pg.container, "sh", "-c",
		`exec psql -h "$(hostname -i)" -U "$0" -d "$1" -v ON_ERROR_STOP=1 -tAq -c "$2"`, role, db, sql).CombinedOutput()
	return string(out), err
}

func startServiceOwnerPostgres(t *testing.T) *rolesPostgres {
	t.Helper()
	pg := startRolesPostgres(t)
	sql, err := filepath.Abs(filepath.Join("..", "..", "scripts", "production", "provision-service-db-owner.sql"))
	if err != nil {
		t.Fatalf("resolve provision-service-db-owner.sql: %v", err)
	}
	if out, err := exec.Command("docker", "cp", sql, pg.container+":/tmp/service-owner.sql").CombinedOutput(); err != nil {
		t.Fatalf("copy provision-service-db-owner.sql into %s: %v\n%s", pg.container, err, out)
	}
	// The state preprod is in: the master user created the database and the service's
	// migrations already ran as the master user.
	pg.mustPsql("owner", "app", "-c", "CREATE DATABASE kratos")
	pg.mustPsql("owner", "kratos", "-c", `
CREATE TYPE identity_state AS ENUM ('active', 'inactive');
CREATE TABLE identities (id bigserial PRIMARY KEY, state identity_state NOT NULL);
CREATE SEQUENCE standalone_seq;
CREATE VIEW active_identities AS SELECT id FROM identities WHERE state = 'active';
CREATE FUNCTION identity_count() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM identities';
CREATE SCHEMA networks;
CREATE TABLE networks.nets (id int PRIMARY KEY);
INSERT INTO identities (state) VALUES ('active');`)
	// A table in the platform's own database, which must stay the master user's.
	pg.mustPsql("owner", "app", "-c", "CREATE TABLE platform_table (id int)")
	return pg
}

const kratosOwnersQuery = `SELECT string_agg(kind || ':' || name || '=' || owner, ',' ORDER BY kind, name) FROM (
  SELECT 'database' AS kind, datname AS name, pg_get_userbyid(datdba) AS owner FROM pg_database WHERE datname = 'kratos'
  UNION ALL SELECT 'relation', n.nspname || '.' || c.relname, pg_get_userbyid(c.relowner)
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname IN ('public', 'networks') AND c.relkind IN ('r', 'v', 'S', 'i')
  UNION ALL SELECT 'function', p.proname, pg_get_userbyid(p.proowner)
    FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public'
  UNION ALL SELECT 'type', t.typname, pg_get_userbyid(t.typowner)
    FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = 'public' AND t.typtype = 'e'
  UNION ALL SELECT 'schema', nspname, pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'networks'
) o`

func TestServiceDBOwnerHandsTheDatabaseAndItsObjectsToTheServiceRole(t *testing.T) {
	pg := startServiceOwnerPostgres(t)

	if out, err := pg.serviceOwner("owner", "kratos", "ory_kratos", "kratos-pass"); err != nil {
		t.Fatalf("provision-service-db-owner.sql as the RDS master user: %v\n%s", err, out)
	}

	got := strings.TrimSpace(pg.mustPsql("postgres", "kratos", "-c", kratosOwnersQuery))
	for _, entry := range strings.Split(got, ",") {
		if !strings.HasSuffix(entry, "=ory_kratos") {
			t.Errorf("%s is not owned by ory_kratos (all owners: %s)", entry, got)
		}
	}
	if !strings.Contains(got, "database:kratos=ory_kratos") {
		t.Errorf("the kratos database is not owned by ory_kratos: %s", got)
	}

	// The service role logs in with its own password and can run a migration on what it now owns.
	out, err := pg.loginAs("ory_kratos", "kratos-pass", "kratos",
		"ALTER TABLE identities ADD COLUMN traits jsonb; CREATE TABLE sessions (id int); SELECT count(*) FROM identities")
	if err != nil {
		t.Fatalf("ory_kratos could not log in and migrate its own database: %v\n%s", err, out)
	}

	// Control: the platform's own database and its objects stay the master user's.
	if owner := strings.TrimSpace(pg.mustPsql("postgres", "postgres", "-c",
		"SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'app'")); owner != "owner" {
		t.Errorf("app database owner = %q, want owner (the master user)", owner)
	}
	if owner := strings.TrimSpace(pg.mustPsql("postgres", "app", "-c",
		"SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'platform_table'")); owner != "owner" {
		t.Errorf("platform_table owner = %q, want owner (the master user)", owner)
	}

	posture := strings.TrimSpace(pg.mustPsql("postgres", "postgres", "-c",
		"SELECT rolcanlogin || ' ' || rolsuper || ' ' || rolbypassrls || ' ' || rolcreatedb || ' ' || rolcreaterole FROM pg_roles WHERE rolname = 'ory_kratos'"))
	if posture != "true false false false false" {
		t.Errorf("ory_kratos (login, super, bypassrls, createdb, createrole) = %q, want %q", posture, "true false false false false")
	}
}

func TestServiceDBOwnerIsIdempotentAndReassertsThePassword(t *testing.T) {
	pg := startServiceOwnerPostgres(t)
	if out, err := pg.serviceOwner("owner", "kratos", "ory_kratos", "first-pass"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	if out, err := pg.serviceOwner("owner", "kratos", "ory_kratos", "second-pass"); err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if out, err := pg.loginAs("ory_kratos", "second-pass", "kratos", "SELECT 1"); err != nil {
		t.Fatalf("ory_kratos could not log in with the password of the latest run: %v\n%s", err, out)
	}
	if out, err := pg.loginAs("ory_kratos", "first-pass", "kratos", "SELECT 1"); err == nil {
		t.Fatalf("ory_kratos still logs in with the password of the first run:\n%s", out)
	}
}

// The chart side of #807: no ExternalSecret that a long-running identity or Git service reads
// may take its database login from the rotating RDS master secret.
func TestIdentityAndGitServicesDoNotConnectAsTheRotatingMasterUser(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatalf("helm is required to render infra/helm/aws-secrets-manager: %v", err)
	}
	const master = "arn:aws:secretsmanager:us-east-1:000000000000:secret:rds!db-master"
	out, err := exec.Command("helm", "template", "asm", filepath.Join(repoRoot(), "infra", "helm", "aws-secrets-manager"),
		"--set", "coreSecrets=true",
		"--set", "region=us-east-1",
		"--set", "platformSecret=loop-runtime/test/platform",
		"--set", "database.host=db.example.internal",
		"--set", "database.masterSecret="+master,
		"--set", "cache.host=cache.example.internal",
		"--set", "cache.authTokenSecret=cache-token",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template aws-secrets-manager: %v\n%s", err, out)
	}
	docs := strings.Split(string(out), "\n---")
	seen := map[string]bool{}
	for _, doc := range docs {
		for _, name := range []string{"ory-kratos-credentials", "ory-hydra-credentials", "gitea-backing-services"} {
			if !strings.Contains(doc, "kind: ExternalSecret") || !strings.Contains(doc, "\n  name: "+name+"\n") {
				continue
			}
			seen[name] = true
			if strings.Contains(doc, master) {
				t.Errorf("ExternalSecret %s reads the RDS master secret, whose password rotates under the running pods", name)
			}
		}
		// Control: the bootstrap credentials still carry the master login, which only short-lived Jobs read.
		if strings.Contains(doc, "kind: ExternalSecret") && strings.Contains(doc, "\n  name: loop-runtime-db-credentials\n") {
			seen["loop-runtime-db-credentials"] = true
			if !strings.Contains(doc, master) {
				t.Errorf("loop-runtime-db-credentials no longer reads the master secret; database-bootstrap needs the owner login")
			}
			for _, key := range []string{"kratos-password", "hydra-password", "gitea-password"} {
				if !strings.Contains(doc, key+":") {
					t.Errorf("loop-runtime-db-credentials has no %s for database-bootstrap to create the service role with", key)
				}
			}
		}
	}
	for _, name := range []string{"ory-kratos-credentials", "ory-hydra-credentials", "gitea-backing-services", "loop-runtime-db-credentials"} {
		if !seen[name] {
			t.Errorf("ExternalSecret %s was not rendered", name)
		}
	}
}
