// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// On staging the platform's CloudNativePG cluster accepts connections about a minute
// before its operator has created each service's database from the Database objects.
// wait-for-postgres ran pg_isready, which answers as soon as the server does, so after
// every nightly rebuild loopdatabases, loopguardrails, loopprompt, loopskills and
// loopstore started, failed with `database "<name>" does not exist` (3D000) and restarted
// two or three times (getloopscale/loop-runtime#418). With an external database the
// init container waits until the service's user opens the service's database.
//
// The test runs the rendered script with stand-ins for the PostgreSQL client tools: the
// server answers from the start, the database exists only once the test creates it.
func TestDataPlaneService_ExternalPostgresWaitsForTheServiceDatabase(t *testing.T) {
	w := asWorkload(t, findDoc(t, renderDataPlane(t, externalPostgresValues), "Deployment", "loop-runtime-memory"))
	wait := w.Spec.Template.Spec.InitContainers[0]
	if wait.Name != "wait-for-postgres" {
		t.Fatalf("first init container = %s, want wait-for-postgres", wait.Name)
	}
	if len(wait.Command) != 3 || wait.Command[0] != "sh" || wait.Command[1] != "-c" {
		t.Fatalf("wait-for-postgres command = %q, want [sh -c <script>]", wait.Command)
	}
	if i := envIndex(wait.Env, "PGPASSWORD"); i < 0 {
		t.Errorf("wait-for-postgres has no PGPASSWORD, so it cannot log in: env %+v", wait.Env)
	} else if ref, _ := wait.Env[i].ValueFrom["secretKeyRef"].(map[string]any); ref["name"] != "looptrace" || ref["key"] != "postgres-password" {
		t.Errorf("PGPASSWORD reads %v, want looptrace/postgres-password", wait.Env[i].ValueFrom)
	}

	waitsForTheDatabase(t, wait, []string{"PGPASSWORD=unused"}, `case " $* " in *" -U looptrace "*) ;; *) echo "psql: wrong user: $*" >&2; exit 2 ;; esac
case " $* " in *" -d looptrace "*) ;; *) echo "psql: wrong database: $*" >&2; exit 2 ;; esac`)
}

// loopdatabases opens a second database at boot, on another cluster whose operator creates it
// later than its own, and exited twice with 3D000 after the rebuild of 2026-12-15 (#418). Each
// URI named in postgres.waitForURIs is opened before the service starts.
func TestDataPlaneService_WaitsForEveryDatabaseItIsToldAbout(t *testing.T) {
	values := strings.Replace(externalPostgresValues, "env:\n", `secretEnv:
  - { name: OTHER_PASSWORD, key: other-password }
env:
  OTHER_URI: "postgres://other:$(OTHER_PASSWORD)@elsewhere:5432/other_admin"
`, 1) + "  waitForURIs: [OTHER_URI]\n"
	w := asWorkload(t, findDoc(t, renderDataPlane(t, values), "Deployment", "loop-runtime-memory"))
	for _, c := range w.Spec.Template.Spec.InitContainers {
		if c.Name != "wait-for-other-databases" {
			continue
		}
		password, uri := envIndex(c.Env, "OTHER_PASSWORD"), envIndex(c.Env, "OTHER_URI")
		if password < 0 || uri < password {
			t.Fatalf("OTHER_URI (%d) needs OTHER_PASSWORD (%d) defined before it", uri, password)
		}
		waitsForTheDatabase(t, c, []string{"OTHER_URI=the-other-uri"},
			`case " $* " in *" the-other-uri "*) ;; *) echo "psql: wrong database: $*" >&2; exit 2 ;; esac`)
		return
	}
	t.Fatal("no init container waits for the database of OTHER_URI")
}

// waitsForTheDatabase runs the script of an init container and fails unless it waits while the
// server answers and the database does not exist, and ends once it does. wrongLogin is shell
// that exits non-zero for a login other than the expected one.
func waitsForTheDatabase(t *testing.T, wait container, env []string, wrongLogin string) {
	t.Helper()
	if len(wait.Command) != 3 {
		t.Fatalf("%s command = %q, want [sh -c <script>]", wait.Name, wait.Command)
	}
	bin, state := t.TempDir(), t.TempDir()
	exists := filepath.Join(state, "database-exists")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The server accepts connections from the start.
	stub("pg_isready", "exit 0")
	// A login succeeds only as the service's user on the service's database, once it exists.
	stub("psql", wrongLogin+`
[ -f '`+exists+`' ] || { echo 'psql: FATAL: database does not exist' >&2; exit 2; }
exit 0`)
	stub("sleep", "exec /bin/sleep 0.05")

	cmd := exec.Command("/bin/sh", "-c", wait.Command[2])
	cmd.Env = append([]string{"PATH=" + bin}, env...)
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() { _ = cmd.Process.Kill() }()

	select {
	case err := <-done:
		t.Fatalf("%s finished (err %v) while the server answered and the database did not exist yet; the service would start and fail with 3D000\n%s", wait.Name, err, output.String())
	case <-time.After(time.Second):
	}

	if err := os.WriteFile(exists, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s failed once the database existed: %v\n%s", wait.Name, err, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s still waits after the database exists\n%s", wait.Name, output.String())
	}
}
