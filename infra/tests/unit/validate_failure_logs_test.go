// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A failed journey on staging was left with no logs to read: the round ended at 06:16Z, the
// 06:00 rebuild tore the clusters down a minute later, and Loki keeps its bucket in the
// emulator's memory (#926). validate.sh now copies the logs of the services the journeys go
// through, and of the failed groups' tenant namespaces, next to the validate log before the
// run ends.

// failedDatabaseRound is a suite in which the group of db-restore fails. It acts as the
// validation identity, whose token names the tenant tn-x.
const failedDatabaseRound = `for i in "${!JOURNEY_GROUPS[@]}"; do
  code=0
  [[ "${JOURNEY_GROUPS[i]}" != *db-restore* ]] || code=1
  echo "$code 3" >"$JOURNEY_GROUPS_WORK_DIR/$i.result"
done
mkdir -p "$STATE_DIR/validate"
echo 'a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c' >"$STATE_DIR/validate/jwt"
echo "  [FAIL] db-restore deletes the journey's database"
exit 1
`

// passingRound is a suite in which every group passes.
const passingRound = `for i in "${!JOURNEY_GROUPS[@]}"; do echo "0 3" >"$JOURNEY_GROUPS_WORK_DIR/$i.result"; done
true
`

// roundRun runs one round of environment with suiteBody as its suite. Staging posts its statuses
// to a GitHub of the test.
func roundRun(t *testing.T, environment, suiteBody string, extraEnv ...string) validateRun {
	t.Helper()
	suite := filepath.Join(t.TempDir(), "suite")
	if err := os.WriteFile(suite, []byte(suiteBody), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"VALIDATE_SUITE_CMD=source " + suite}
	if environment == "staging" {
		h := newValidateHarness(t)
		token := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "DEPLOY_GITHUB_API="+h.server.URL, "DEPLOY_STATUS_TOKEN_FILE="+token)
	}
	return runValidate(t, "infra/"+environment+"/validate.sh", []string{validatedSHA}, append(env, extraEnv...)...)
}

// keptLogs are the files of a kept directory, by name.
func keptLogs(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("no logs were kept in %s: %v", dir, err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(data)
	}
	return files
}

func TestAFailedStagingRoundKeepsTheServiceLogsNextToItsValidateLog(t *testing.T) {
	run := roundRun(t, "staging", failedDatabaseRound)
	if run.err == nil {
		t.Fatalf("a round with a failed journey exited 0:\n%s", run.out)
	}
	dir := filepath.Join(run.dir, "state", "logs", validatedSHA+".services")
	files := keptLogs(t, dir)
	for _, want := range []string{
		"core.loop-runtime-system.loop-runtime-api-7f-a.log",
		"core.loop-runtime-system.loop-console-5c-b.log",
		"core.loop-runtime-system.loop-console-dashboard-9-c.log",
		"core.loop-runtime-data-plane.loopdatabases-6d-d.log",
		// A container that restarted during the round: what it printed before it ended.
		"core.loop-runtime-data-plane.loopdatabases-6d-d.previous.log",
		// The tenant clusters, their poolers, the database proxy and the restores.
		"core.loop-runtime-tenant-databases.tenant-postgres-1-1.log",
		"core.loop-runtime-tenant-databases.loopdatabases-proxy-1-e.log",
		// The namespaces of the failed group's tenant, on every cluster.
		"cell-0.loop-runtime-tn-x-web-production.loop-runtime-api-7f-a.log",
		"secrets.loop-runtime-tn-x-web-production.loop-runtime-api-7f-a.log",
	} {
		if _, ok := files[want]; !ok {
			t.Errorf("the round kept no %s; it kept %v", want, keys(files))
		}
	}
	for _, unwanted := range []string{"core.loop-runtime-data-plane.looprag-2-f.log", "core.loop-runtime-system.looprag-2-f.log"} {
		if _, ok := files[unwanted]; ok {
			t.Errorf("the round kept %s, a service its journeys do not go through", unwanted)
		}
	}
	if !strings.Contains(run.kubectl, "get namespaces -l runtime.getloopscale.com/tenant=tn-x") {
		t.Errorf("the namespaces of the failed group's tenant were not asked for:\n%s", run.kubectl)
	}
	since := regexp.MustCompile(`logs pod/loopdatabases-6d-d --all-containers --prefix --timestamps --since-time=\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`)
	if !since.MatchString(run.kubectl) {
		t.Errorf("the logs were not asked for since the round started:\n%s", run.kubectl)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the directory of the kept logs is not private: %v %v", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Join(dir, "core.loop-runtime-data-plane.loopdatabases-6d-d.log")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("a kept log is not private: %v %v", info.Mode(), err)
	}
	if !strings.Contains(run.stagingLog, dir) {
		t.Errorf("the validate log does not say where the service logs are:\n%s", run.stagingLog)
	}
}

// A service's log can print a token: the staging copies are redacted as preprod's evidence is,
// for the secrets of the environment and the run, and for whatever has the shape of a credential.
func TestAFailedStagingRoundRedactsTheServiceLogsItKeeps(t *testing.T) {
	appKey := filepath.Join(t.TempDir(), "github-app.json")
	if err := os.WriteFile(appKey, []byte(`{"app-id":"1","private-key":"planted-app-key-material-0123456789"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	planted := []string{
		// A secret of the environment, from its file.
		"planted-app-key-material-0123456789",
		// The validation identity's token, which the round wrote (failedDatabaseRound).
		"a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c",
		// Tokens no file of the run holds.
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwbGFudGVkIn0.c2lnbmF0dXJlLXBsYW50ZWQ",
		"ory_st_PlantedSessionToken0123456789",
		"loopscale_live_PlantedApiKey0123456789",
		"sk_test_PlantedStripeKey0123",
		"ghs_PlantedInstallationToken0123456789",
		"planted-db-password",
	}
	line := "Authorization: Bearer " + planted[2] + " key=" + planted[0] + " jwt=" + planted[1] + " session=" + planted[3] +
		" api=" + planted[4] + " stripe=" + planted[5] + " github=" + planted[6] + " uri=postgres://loopdatabases:" + planted[7] + "@db:5432/x"
	run := roundRun(t, "staging", failedDatabaseRound, "VALIDATE_GITHUB_APP_FILE="+appKey, "PLANTED_IN_LOGS="+line)
	if run.err == nil {
		t.Fatalf("a round with a failed journey exited 0:\n%s", run.out)
	}
	files := keptLogs(t, filepath.Join(run.dir, "state", "logs", validatedSHA+".services"))
	kept := files["core.loop-runtime-data-plane.loopdatabases-6d-d.log"]
	if !strings.Contains(kept, "[redacted]") || !strings.Contains(kept, "postgres://loopdatabases:[redacted]@db:5432/x") {
		t.Errorf("the kept log is not the service's, redacted:\n%s", kept)
	}
	for name, text := range files {
		for _, secret := range planted {
			if strings.Contains(text, secret) {
				t.Errorf("%s keeps %q:\n%s", name, secret, text)
			}
		}
	}
}

func TestAPassingRoundKeepsNoServiceLogs(t *testing.T) {
	run := roundRun(t, "staging", passingRound)
	if run.err != nil {
		t.Fatalf("a passing round failed: %v\n%s", run.err, run.out)
	}
	if strings.Contains(run.kubectl, " logs ") {
		t.Errorf("a passing round read service logs:\n%s", run.kubectl)
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state", "logs", validatedSHA+".services")); !os.IsNotExist(err) {
		t.Errorf("a passing round left a directory of service logs: %v", err)
	}
}

func TestAFailedPreprodRoundKeepsTheServiceLogsInItsEvidenceRedacted(t *testing.T) {
	run := roundRun(t, "preprod", failedDatabaseRound)
	if run.err == nil {
		t.Fatalf("a round with a failed journey exited 0:\n%s", run.out)
	}
	files := keptLogs(t, filepath.Join(run.dir, "validate-evidence", validatedSHA+".services"))
	kept, ok := files["core.loop-runtime-data-plane.loopdatabases-6d-d.log"]
	if !ok {
		t.Fatalf("the evidence has no log of loopdatabases; it has %v", keys(files))
	}
	if !strings.Contains(kept, "[redacted]") {
		t.Errorf("the kept log is not the service's:\n%s", kept)
	}
	for name, text := range files {
		if strings.Contains(text, "a-secret-of-the-environment") {
			t.Errorf("%s in the evidence is not redacted:\n%s", name, text)
		}
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
