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
	stub("psql", `case " $* " in *" -U looptrace "*) ;; *) echo "psql: wrong user: $*" >&2; exit 2 ;; esac
case " $* " in *" -d looptrace "*) ;; *) echo "psql: wrong database: $*" >&2; exit 2 ;; esac
[ -f '`+exists+`' ] || { echo 'psql: FATAL: database "looptrace" does not exist' >&2; exit 2; }
exit 0`)
	stub("sleep", "exec /bin/sleep 0.05")

	cmd := exec.Command("/bin/sh", "-c", wait.Command[2])
	cmd.Env = []string{"PATH=" + bin, "PGPASSWORD=unused"}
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
		t.Fatalf("wait-for-postgres finished (err %v) while the server answered and the database did not exist yet; the service would start and fail with 3D000\n%s", err, output.String())
	case <-time.After(time.Second):
	}

	if err := os.WriteFile(exists, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("wait-for-postgres failed once the database existed: %v\n%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("wait-for-postgres still waits after the database exists\n%s", output.String())
	}
}
