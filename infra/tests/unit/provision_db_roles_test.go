// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
	"github.com/getloopscale/loop-runtime/infra/tests/testimages"
)

// The image database-bootstrap runs the roles SQL with (infra/helm/database-bootstrap/values.yaml).
const provisionRolesPostgresImage = testimages.Postgres

// rolesPostgres is a throwaway Postgres in Docker with a database `app` owned by `owner`, the
// role RDS gives as its master user: CREATEROLE, CREATEDB and INHERIT, a member of
// rds_superuser, and not a superuser.
type rolesPostgres struct {
	t         *testing.T
	container string
}

func startRolesPostgres(t *testing.T) *rolesPostgres {
	t.Helper()
	if out, err := exec.Command("docker", "pull", "-q", provisionRolesPostgresImage).CombinedOutput(); err != nil {
		t.Fatalf("pull %s: %v\n%s", provisionRolesPostgresImage, err, out)
	}
	out, err := exec.Command("docker", "run", "-d", "--rm", "-e", "POSTGRES_PASSWORD=unused", provisionRolesPostgresImage).CombinedOutput()
	if err != nil {
		t.Fatalf("start %s: %v\n%s", provisionRolesPostgresImage, err, out)
	}
	pg := &rolesPostgres{t: t, container: strings.TrimSpace(string(out))}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", pg.container).Run() })

	deadline := time.Now().Add(120 * time.Second)
	for {
		// The image runs a temporary server on the socket alone during its init, then restarts:
		// only the final server listens on TCP.
		if exec.Command("docker", "exec", pg.container, "pg_isready", "-q", "-h", "127.0.0.1").Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Postgres in %s did not answer within 120 s", pg.container)
		}
		time.Sleep(time.Second)
	}
	// RDS's master user: never SUPERUSER, a member of rds_superuser, which holds CREATEROLE and
	// CREATEDB without being a superuser either (#656).
	pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE rds_superuser NOLOGIN NOSUPERUSER CREATEROLE CREATEDB")
	pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE owner LOGIN NOSUPERUSER INHERIT CREATEDB CREATEROLE IN ROLE rds_superuser")
	pg.mustPsql("postgres", "postgres", "-c", "CREATE DATABASE app OWNER owner")

	sql, err := filepath.Abs(filepath.Join("..", "..", "scripts", "production", "provision-db-roles.sql"))
	if err != nil {
		t.Fatalf("resolve provision-db-roles.sql: %v", err)
	}
	if out, err := exec.Command("docker", "cp", sql, pg.container+":/tmp/roles.sql").CombinedOutput(); err != nil {
		t.Fatalf("copy provision-db-roles.sql into %s: %v\n%s", pg.container, err, out)
	}
	return pg
}

func (pg *rolesPostgres) psql(user, db string, args ...string) (string, error) {
	cmd := append([]string{"exec", pg.container, "psql", "-U", user, "-d", db, "-v", "ON_ERROR_STOP=1", "-tAq"}, args...)
	out, err := exec.Command("docker", cmd...).CombinedOutput()
	return string(out), err
}

func (pg *rolesPostgres) mustPsql(user, db string, args ...string) string {
	pg.t.Helper()
	out, err := pg.psql(user, db, args...)
	if err != nil {
		pg.t.Fatalf("psql as %s on %s %v: %v\n%s", user, db, args, err, out)
	}
	return out
}

// provision runs the roles SQL as database-bootstrap does: as the database's owner, with the
// three passwords as psql variables.
func (pg *rolesPostgres) provision(user string) (string, error) {
	return pg.psql(user, "app",
		"-v", "api_password=api-pass", "-v", "worker_password=worker-pass", "-v", "cloud_password=cloud-pass",
		"-f", "/tmp/roles.sql")
}

const rolesPosture = `SELECT rolname || ' ' || rolcanlogin || ' ' || rolsuper || ' ' || rolbypassrls || ' ' || rolcreatedb || ' ' || rolcreaterole
FROM pg_roles WHERE rolname IN ('loop_runtime_api', 'loop_runtime_worker', 'loop_console') ORDER BY rolname`

const rolesExpectedPosture = "loop_console true false false false false\n" +
	"loop_runtime_api true false false false false\n" +
	"loop_runtime_worker true false false false false"

// A managed database's master user is not a superuser, and Postgres refuses to let anyone but
// a superuser even name the SUPERUSER attribute in ALTER ROLE. preprod's RDS refused the SQL
// this way and the platform install stopped (getloopscale/loop-runtime#642).
// The stand-in owner is RDS's master user: LOGIN NOSUPERUSER INHERIT CREATEDB CREATEROLE and a
// member of rds_superuser. Like it, it may not name SUPERUSER in ALTER ROLE (#656).
func TestProvisionDBRolesOwnerIsTheRDSMasterRole(t *testing.T) {
	dockertest.Require(t)
	pg := startRolesPostgres(t)

	const posture = `SELECT o.rolcanlogin || ' ' || o.rolsuper || ' ' || o.rolinherit || ' ' || o.rolcreatedb || ' ' || o.rolcreaterole || ' ' ||
EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles g ON g.oid = m.roleid WHERE g.rolname = 'rds_superuser' AND m.member = o.oid)
FROM pg_roles o WHERE o.rolname = 'owner'`
	if got := strings.TrimSpace(pg.mustPsql("postgres", "postgres", "-c", posture)); got != "true false true true true true" {
		t.Fatalf("owner (login, super, inherit, createdb, createrole, member of rds_superuser) = %q, want %q", got, "true false true true true true")
	}
	pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE plain LOGIN")
	if out, err := pg.psql("owner", "app", "-c", "ALTER ROLE plain NOSUPERUSER"); err == nil {
		t.Fatalf("the owner named SUPERUSER in ALTER ROLE, which RDS refuses:\n%s", out)
	}
}

func TestProvisionDBRolesRunsAsANonSuperuserOwner(t *testing.T) {
	dockertest.Require(t)
	pg := startRolesPostgres(t)

	if out, err := pg.provision("owner"); err != nil {
		t.Fatalf("the roles SQL must run as a database owner without SUPERUSER, as on RDS: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(pg.mustPsql("owner", "app", "-c", rolesPosture)); got != rolesExpectedPosture {
		t.Fatalf("role posture after provisioning:\n%s\nwant:\n%s", got, rolesExpectedPosture)
	}
	// Idempotent: database-bootstrap runs it on every sync.
	if out, err := pg.provision("owner"); err != nil {
		t.Fatalf("a second run must pass too: %v\n%s", err, out)
	}
	for _, user := range []string{"loop_runtime_api", "loop_runtime_worker", "loop_console"} {
		if got := strings.TrimSpace(pg.mustPsql("postgres", "app", "-c", "SELECT has_database_privilege('"+user+"', 'app', 'CONNECT')")); got != "t" {
			t.Fatalf("%s must be able to connect to the database, got %q", user, got)
		}
	}
}

// The in-cluster Postgres of staging and the developer stack runs the SQL as its superuser.
func TestProvisionDBRolesRunsAsTheSuperuser(t *testing.T) {
	dockertest.Require(t)
	pg := startRolesPostgres(t)

	if out, err := pg.provision("postgres"); err != nil {
		t.Fatalf("the roles SQL must run as the superuser: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(pg.mustPsql("postgres", "app", "-c", rolesPosture)); got != rolesExpectedPosture {
		t.Fatalf("role posture after provisioning:\n%s\nwant:\n%s", got, rolesExpectedPosture)
	}
}

// The SQL no longer forces NOSUPERUSER and NOBYPASSRLS, so it must refuse a role that holds
// either: loop-runtime-api and loop-console refuse to serve over such a role anyway, and the
// install should stop at the database, where the cause is plain.
func TestProvisionDBRolesRefusesARoleThatBypassesRowSecurity(t *testing.T) {
	dockertest.Require(t)
	for _, attribute := range []string{"BYPASSRLS", "SUPERUSER"} {
		t.Run(attribute, func(t *testing.T) {
			pg := startRolesPostgres(t)
			pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE loop_runtime_worker LOGIN "+attribute)

			out, err := pg.provision("owner")
			if err == nil {
				t.Fatalf("the roles SQL must fail when loop_runtime_worker has %s, it passed:\n%s", attribute, out)
			}
			if !strings.Contains(out, "loop_runtime_worker") {
				t.Fatalf("the failure must name the role, got:\n%s", out)
			}
		})
	}
}

// prod-host's CloudNativePG cluster gives the database's owner CREATEROLE and not CREATEDB,
// and Postgres lets only a role with CREATEDB name the attribute in ALTER ROLE, even to turn
// it off. The SQL stopped there and database-bootstrap never reached the migrations.
func TestProvisionDBRolesRunsAsAnOwnerWithoutCreatedb(t *testing.T) {
	dockertest.Require(t)
	pg := startRolesPostgres(t)
	pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE cnpg_owner LOGIN NOSUPERUSER NOCREATEDB CREATEROLE")
	pg.mustPsql("postgres", "postgres", "-c", "ALTER DATABASE app OWNER TO cnpg_owner")

	for run := 1; run <= 2; run++ {
		if out, err := pg.provision("cnpg_owner"); err != nil {
			t.Fatalf("run %d: the roles SQL must run as an owner with CREATEROLE and without CREATEDB: %v\n%s", run, err, out)
		}
	}
	if got := strings.TrimSpace(pg.mustPsql("postgres", "app", "-c", rolesPosture)); got != rolesExpectedPosture {
		t.Fatalf("role posture after provisioning:\n%s\nwant:\n%s", got, rolesExpectedPosture)
	}
}

// A role created earlier with CREATEDB, by hand or by a fixture, still loses it: the SQL
// takes it away when it is there. The superuser runs it, as on staging.
func TestProvisionDBRolesTakesCreatedbFromARoleThatHasIt(t *testing.T) {
	dockertest.Require(t)
	pg := startRolesPostgres(t)
	pg.mustPsql("postgres", "postgres", "-c", "CREATE ROLE loop_console LOGIN CREATEDB")

	if out, err := pg.provision("postgres"); err != nil {
		t.Fatalf("the roles SQL must pass: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(pg.mustPsql("postgres", "app", "-c", rolesPosture)); got != rolesExpectedPosture {
		t.Fatalf("role posture after provisioning:\n%s\nwant:\n%s", got, rolesExpectedPosture)
	}
}
