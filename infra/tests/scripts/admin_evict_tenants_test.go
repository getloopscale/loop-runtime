// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scripts

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// admin-evict-tenants.sh evicts tenants through the API. These tests run it
// against stub kubectl/pkill/sleep that record what they were asked to do, so
// no cluster is touched.

// evictPassword is a fixture marker, not a credential: the tests look for it
// in what the script hands to kubectl. The URL is assembled so no connection
// string literal sits in the source.
const evictPassword = "fixture-password-marker"

var evictDatabaseURL = "postgres" + "://loop_runtime:" + evictPassword + "@db.internal:5432/loop_runtime?sslmode=disable"

// evictStubs writes kubectl, pkill and sleep stubs into a fresh dir. kubectl
// serves an empty list for every get, the api Secret for "get secret", and
// records the arguments and stdin of "run" into dir/run.args and dir/run.stdin
// before exiting with runExit.
func evictStubs(t *testing.T, runExit int) string {
	t.Helper()
	dir := t.TempDir()
	secret := `{"data":{"DATABASE_URL":"` + base64.StdEncoding.EncodeToString([]byte(evictDatabaseURL)) +
		`","LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET":"` + base64.StdEncoding.EncodeToString([]byte(evictPassword)) + `"}}`
	kubectl := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *' get secret '*) printf '%s' " + shellQuote(secret) + " ;;\n" +
		"  *' run '*) printf '%s\\n' \"$@\" > " + shellQuote(filepath.Join(dir, "run.args")) +
		"; cat > " + shellQuote(filepath.Join(dir, "run.stdin")) + "; exit " + string(rune('0'+runExit)) + " ;;\n" +
		"esac\n" +
		"exit 0\n"
	for name, body := range map[string]string{
		"kubectl": kubectl,
		"pkill":   "#!/bin/sh\nexit 1\n",
		"sleep":   "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The script reads the Secret with jq, which the run's PATH (the stubs, /usr/bin and /bin)
	// has only where jq is installed there: the gate's job image has it in /usr/local/bin.
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatalf("tools/admin-evict-tenants.sh needs jq on PATH: %v", err)
	}
	if err := os.Symlink(jq, filepath.Join(dir, "jq")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runEvict(t *testing.T, stubDir string, args ...string) (int, string) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "tools", "admin-evict-tenants.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+stubDir+string(os.PathListSeparator)+"/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &exitErr):
		return exitErr.ExitCode(), string(out)
	default:
		t.Fatalf("run: %v", err)
		return -1, ""
	}
}

// The database step is the API's eviction, which deletes the tenants in one
// transaction that first queues the objects of their source archives and
// image repositories; a DELETE run by the script left those objects stored
// with nothing to find them.
func TestEvictTenants_DeletesThroughTheAPIEviction(t *testing.T) {
	dir := evictStubs(t, 0)

	code, out := runEvict(t, dir, "--pattern", "tn-lt-%")

	if code != 0 || !strings.Contains(out, "=== DONE ===") {
		t.Fatalf("exit = %d, want 0 and DONE\n%s", code, out)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "run.args"))
	stdin, _ := os.ReadFile(filepath.Join(dir, "run.stdin"))
	if !strings.Contains(string(args), "/api/v1/admin/tenants/evict") {
		t.Errorf("the database step does not call the API eviction:\n%s", args)
	}
	if !strings.Contains(string(args), `{\"pattern\":\"tn-lt-%\"}`) {
		t.Errorf("the pattern was not sent as the JSON body of the eviction:\n%s", args)
	}
	for _, sql := range []string{"DELETE FROM", "psql"} {
		if strings.Contains(string(stdin)+string(args), sql) {
			t.Errorf("the script still runs %s against the database itself:\n%s\n%s", sql, args, stdin)
		}
	}
}

// The admin service secret must not be written into the pod spec, where
// `kubectl get pod -o yaml` and the API server audit log both show it.
func TestEvictTenants_KeepsTheAdminSecretOutOfThePodSpec(t *testing.T) {
	dir := evictStubs(t, 0)

	if code, out := runEvict(t, dir, "--pattern", "tn-lt-%"); code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	args, err := os.ReadFile(filepath.Join(dir, "run.args"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), evictPassword) {
		t.Fatalf("a secret is in the pod spec:\n%s", args)
	}
	if !strings.Contains(string(args), "secretKeyRef") || !strings.Contains(string(args), "LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET") {
		t.Fatalf("the pod must read the admin service secret from its Secret:\n%s", args)
	}
}

// A failed database step used to be piped through `tail`, so the run still
// printed DONE and exited 0.
func TestEvictTenants_FailsWhenTheDatabaseStepFails(t *testing.T) {
	dir := evictStubs(t, 3)

	code, out := runEvict(t, dir, "--pattern", "tn-lt-%")

	if code == 0 || strings.Contains(out, "=== DONE ===") {
		t.Fatalf("exit = %d, want a failure without DONE\n%s", code, out)
	}
}

func TestEvictTenants_RefusesAPatternThatIsNotATenantPrefix(t *testing.T) {
	for _, pattern := range []string{"tn-lt-'; DROP TABLE tenants; --%", "tn-lt-", "prod-%", "tn_%", "%", "tn-%"} {
		t.Run(pattern, func(t *testing.T) {
			dir := evictStubs(t, 0)

			code, _ := runEvict(t, dir, "--pattern", pattern)

			if code != 1 {
				t.Fatalf("exit = %d, want 1 (usage)", code)
			}
			if _, err := os.Stat(filepath.Join(dir, "run.args")); err == nil {
				t.Fatal("the database step ran for a refused pattern")
			}
		})
	}
}

// Two runs started in the same second named their pods alike ("api-evict-"
// and the epoch second), so the second run failed on a name in use. Each run
// names its pod on its own, with the second pinned by a stub date.
func TestEvictTenants_NamesEachRunsPodOnItsOwn(t *testing.T) {
	names := map[string]bool{}
	for range 2 {
		dir := evictStubs(t, 0)
		if err := os.WriteFile(filepath.Join(dir, "date"), []byte("#!/bin/sh\necho 1766400000\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if code, out := runEvict(t, dir, "--pattern", "tn-lt-%"); code != 0 {
			t.Fatalf("exit = %d\n%s", code, out)
		}
		args, err := os.ReadFile(filepath.Join(dir, "run.args"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(args), "\n")
		var pod string
		for i, l := range lines {
			if l == "run" && i+1 < len(lines) {
				pod = lines[i+1]
			}
		}
		if pod == "" {
			t.Fatalf("no pod name in the run:\n%s", args)
		}
		names[pod] = true
	}
	if len(names) != 2 {
		t.Fatalf("two runs in the same second named their pods %v, want two names", names)
	}
}
