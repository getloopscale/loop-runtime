// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// infra/validate/validate.sh runs the same journeys and screens against staging and preprod.
// These tests run it with stand-ins for the suite, the screens and the machine's commands.

var dogfoodLabels = regexp.MustCompile(`Label\("live", "dogfood", "([^"]+)"`)

// validateRun is one run of validate.sh with a suite that records its groups and variables.
type validateRun struct {
	out      string
	err      error
	groups   string
	env      string
	evidence string
	kubectl  string
	// seeds are the identities seed_token seeded, one per line; stagingLog is the log of a
	// staging run; dir is the run's directory.
	seeds      string
	stagingLog string
	// order is what seed_token did, one line each, in order: "grant <hash of an address>"
	// for each address the console was asked to grant, "seed <address>" for each seed, and
	// "exchange <identity directory>" for each session exchanged at the console.
	order string
	dir   string
}

// journeys are the labels the run's groups select.
func (r validateRun) journeys() []string {
	var labels []string
	for _, line := range strings.Fields(strings.ReplaceAll(r.groups, "||", " ")) {
		if !strings.HasSuffix(line, ":") {
			labels = append(labels, line)
		}
	}
	slices.Sort(labels)
	return labels
}

const recordSuite = `for g in "${JOURNEY_GROUPS[@]}"; do echo "$g"; done >"$RECORD/groups"
env | grep ^LOOP_RUNTIME_DOGFOOD_ >"$RECORD/env"
echo "${JOURNEY_GROUPS_DEADLINE:-} ${JOURNEY_GROUPS_DURATIONS:-}" >"$RECORD/plan"
env | grep ^JOURNEY_GROUPS_ | sort >"$RECORD/admission"
`

// runValidate runs script with commands of the machine replaced: aws writes a secret,
// kubectl records what it is asked.
func runValidate(t *testing.T, script string, args []string, extraEnv ...string) validateRun {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("bin/aws", `case "$*" in
  *"$MISSING_SECRET"*) exit 1 ;;
  *preprod/github-app*) cat "$RECORD/github-app.json" ;;
  *preprod/stripe*) echo '{"api-key":"sk_test_0123456789abcdef","webhook-secret":"whsec_x","price-pro":"price_x"}' ;;
  *get-secret-value*) echo a-secret-of-the-environment ;;
esac`)
	write("bin/kubectl", `echo "$*" >>"$RECORD/kubectl"
[[ -z "$MISSING_CONTEXT" || "$*" != *"--context $MISSING_CONTEXT "* ]] || exit 1
case "$*" in *api/v1/rules*) jq -c "${STORE_RULES:-.}" "$RULES" ;; *clusterIP*) echo 172.20.0.1 ;; *"apply -f -"*) cat >>"$RECORD/kubectl" ;;
  *"grant-early-access"*) sed 's/^/grant /' >>"$RECORD/order" ;;
  # The pods of any namespace, and one namespace of each tenant on each cluster.
  *"get pods"*) printf '%s\n' loop-runtime-api-7f-a loop-console-5c-b loop-console-dashboard-9-c loopdatabases-6d-d loopdatabases-proxy-1-e tenant-postgres-1-1 looprag-2-f ;;
  *"get namespaces -l runtime.getloopscale.com/tenant="*) echo loop-runtime-tn-x-web-production ;;
  # Only loopdatabases restarted, so only it has the logs of a container before.
  *" logs pod/"*--previous*) [[ "$*" == *loopdatabases-6d-d* ]] || exit 1; echo "before the restart: a-secret-of-the-environment" ;;
  *" logs pod/"*) echo "a line of the service with a-secret-of-the-environment ${PLANTED_IN_LOGS:-}" ;; esac`)
	writeAppSecret(t, filepath.Join(dir, "github-app.json"))
	write("bin/curl", `out=/dev/stdout code=200 answer=
while (( $# )); do case "$1" in -o) out=$2; shift ;; -D) headers=$2; shift ;; -H) header=$2; shift ;; -w) status=yes; shift ;; -d) data=$2; shift ;; https://* | http://*) url=$1 ;; esac; shift; done
# Commit statuses are recorded, one JSON body per line.
[[ "$url" != */statuses/* ]] || { echo "$data" | tr -d "\n" >>"$RECORD/statuses"; echo >>"$RECORD/statuses"; exit 0; }
case "$url" in
  */repos/getloopscale/preprod-fixture-app/installation)
    answer='{"id":7,"account":{"login":"getloopscale"}}'; [[ -z "$APP_NOT_INSTALLED" ]] || { code=404 answer='{}'; } ;;
  */access_tokens) code=201 answer='{"token":"ghs_stand_in"}' ;;
  */installation/repositories*) answer=${APP_REACHES:-'{"total_count":1,"repositories":[{"full_name":"getloopscale/preprod-fixture-app"}]}'} ;;
  */installation/token) exit 0 ;;
  */v1/auth/session/token)
    # The first EXCHANGE_429 exchanges are refused by the console's rate limit.
    n=$(( $(cat "$RECORD/exchanges" 2>/dev/null || echo 0) + 1 )); echo "$n" >"$RECORD/exchanges"
    [[ "$header" != @* ]] || echo "exchange $(dirname "${header#@}")" >>"$RECORD/order"
    if (( n <= ${EXCHANGE_429:-0} )); then
      code=429 answer='{"error":"too many requests"}'
      [[ -z "$headers" ]] || printf 'HTTP/1.1 429 Too Many Requests\r\nRetry-After: 1\r\n\r\n' >"$headers"
    else
      answer='{"access_token":"a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c"}'
    fi ;;
esac
[[ -z "$answer$status" ]] || { echo "$answer" >"$out"; echo "$code"; exit 0; }
echo '{"data":[{"status":"'"${WEBHOOK:-enabled}"'","url":"https://app.preprod.getloopscale.com/v1/webhooks/stripe"}]}'`)
	// python3 is the preprod runner's: Amazon Linux 2023 ships Python 3.9, so the stand-in runs
	// each script without what later versions added. Counter.total (3.10) stopped the first
	// preprod validation on 2026-12-18.
	write("bin/python39.py", python39Shim)
	write("bin/python3", `case "$*" in *getaddrinfo*|*"import yaml"*) exit 0 ;; esac
exec `+lookPath(t, "python3")+` "$(dirname "$0")/python39.py" "$@"`)
	// A test that runs the screen pass's container names its own stand-in in DOCKER_DOUBLE.
	write("bin/docker", `[[ -z "$DOCKER_DOUBLE" ]] || exec "$DOCKER_DOUBLE" "$@"`)
	// A test that sets PRESSURE_SEQUENCE to a directory of numbered files has each read of
	// PRESSURE_SEQUENCE_TARGET by awk see the next of them (the last one from then on), as
	// /proc/pressure changes between reads; PRESSURE_SEQUENCE/count says how many reads there were.
	write("bin/awk", `if [[ -n "${PRESSURE_SEQUENCE:-}" && "${!#}" == "${PRESSURE_SEQUENCE_TARGET:-}" ]]; then
  n=$(( $(cat "$PRESSURE_SEQUENCE/count" 2>/dev/null || echo 0) + 1 ))
  last=$(cat "$PRESSURE_SEQUENCE/last") && cp "$PRESSURE_SEQUENCE/$(( n < last ? n : last ))" "$PRESSURE_SEQUENCE_TARGET" &&
    echo "$n" >"$PRESSURE_SEQUENCE/count" || { echo "the pressure sequence could not give read $n" >&2; exit 3; }
fi
exec `+lookPath(t, "awk")+` "$@"`)
	// A test that sets SLEEP_DOUBLE has every sleep recorded and skipped, so a five minute wait
	// takes no time.
	write("bin/sleep", `[[ -z "$SLEEP_DOUBLE" ]] || { echo "$*" >>"$RECORD/sleeps"; exit 0; }
exec `+lookPath(t, "sleep")+` "$@"`)
	// The seed seed_token builds: it records, for each identity, its address, where its
	// password came from and its arguments, and writes a session.
	write("bin/go", `[[ "$1" == build ]] || exit 1
while (( $# )); do [[ "$1" == -o ]] && out=$2; shift; done
cat >"$out" <<'SEED'
#!/usr/bin/env bash
printf '%s file=%s password=%s args=%s\n' "$EMAIL" "$SEED_PASSWORD_FILE" "${SEED_PASSWORD:+set}" "$*" >>"$RECORD/seeds"
echo "seed $EMAIL" >>"$RECORD/order"
echo a-session >"$SESSION_FILE"
SEED
chmod +x "$out"`)
	// The suite's command is sourced into validate.sh, so it can read its arrays.
	suite := write("suite", recordSuite+`echo "a line with a-secret-of-the-environment"
echo "  [FAIL] only when asked" | grep -c "$FAIL_SUITE" >/dev/null && exit 1
true`)
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), script)}, args...)...)
	for _, v := range os.Environ() {
		// SLEEP_DOUBLE and PRESSURE_SEQUENCE too: inherited from the shell, they would change every test.
		if !strings.HasPrefix(v, "LOOP_RUNTIME_DOGFOOD_") && !strings.HasPrefix(v, "VALIDATE_") && !strings.HasPrefix(v, "SLEEP_DOUBLE=") && !strings.HasPrefix(v, "PRESSURE_SEQUENCE") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
		"RECORD="+dir, "RUNNER_TEMP="+dir, "KUBECONFIG="+filepath.Join(dir, "kubeconfig"), "MISSING_SECRET=none", "FAIL_SUITE=never", "RULES="+loadedRules(t),
		"VALIDATE_CHECKOUT="+dir, "VALIDATE_TOKEN_CMD=true", "VALIDATE_PLAN_CMD=true", "VALIDATE_BIND_CMD=true", "VALIDATE_CLEAR_CMD=true",
		"VALIDATE_SUITE_CMD=source "+suite, "VALIDATE_SCREENS_CMD=true", "DEPLOY_STATE_DIR="+filepath.Join(dir, "state"),
		// staging's check of the host's OpenAI key (alarm.sh check-openai-key) passes.
		"VALIDATE_ALARM_SCRIPT="+write("bin/alarm.sh", "exit 0\n"))
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "validate-secrets", "*")); len(left) > 0 {
		t.Errorf("the run left its secrets behind: %v", left)
	}
	return validateRun{out: string(out), err: err, groups: read("groups"), env: read("env"), kubectl: read("kubectl"),
		evidence: read("validate-evidence/" + validatedSHA + ".validate.log"), seeds: read("seeds"), order: read("order"),
		stagingLog: read("state/logs/" + validatedSHA + ".validate.log"), dir: dir}
}

var renderedRules = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "rules-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	// What Prometheus answers on /api/v1/rules when it loads every rule file of the commit.
	return exec.Command("bash", "-c", `set -e
python3 -I "$1/infra/staging/metrics-store/render_rules.py" "$2"
python3 -I -c 'import glob, json, sys, yaml
groups = [g for f in glob.glob(sys.argv[1] + "/*.yml") for g in yaml.safe_load(open(f))["groups"]]
print(json.dumps({"data": {"groups": [{"rules": [{"type": "alerting", "name": r["alert"], "labels": r.get("labels", {}), "health": "ok"} for r in g["rules"] if "alert" in r]} for g in groups]}}))' "$2"`,
		"bash", repoRoot(), dir).Output()
})

// loadedRules is the answer of a metrics store that loads every alert of the commit.
func loadedRules(t *testing.T) string {
	t.Helper()
	rules, err := renderedRules()
	if err != nil {
		t.Fatalf("render the alert rules: %v", err)
	}
	path := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(path, rules, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeAppSecret writes the secret of a GitHub App with a key of this test.
func writeAppSecret(t *testing.T, path string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	secret, err := json.Marshal(map[string]string{"app-id": "1", "private-key": string(block)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, secret, 0o600); err != nil {
		t.Fatal(err)
	}
}

func lookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// stagingRun runs the staging validation against a GitHub of the test.
func stagingRun(t *testing.T) validateRun {
	t.Helper()
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, "DEPLOY_GITHUB_API="+h.server.URL, "DEPLOY_STATUS_TOKEN_FILE="+token)
}

// Nothing falls back to staging: the environment is an argument, and an unknown one is refused.
func TestValidateRefusesARunThatNamesNoEnvironment(t *testing.T) {
	for _, args := range [][]string{{}, {validatedSHA}, {"production", validatedSHA}, {"../staging", validatedSHA}, {"preprod"}} {
		run := runValidate(t, "infra/validate/validate.sh", args)
		if run.err == nil || !strings.Contains(run.out, "usage: ") || run.groups != "" {
			t.Errorf("validate.sh %v ran: %v\n%s", args, run.err, run.out)
		}
	}
}

// Staging runs every journey of the suite but those no environment has the means for.
func TestStagingLeavesNoJourneyOut(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	// cell-operator-rollback waits for slice 1, the second deploy and the rollback through the
	// cell operator: it joins a group once each of its steps passes on staging.
	// environment-deletion needs what the API does not offer yet: the removal of an app, the
	// ENVIRONMENT_DELETED status, the environment.deleted event and the end of a team's deletion
	// after its grace period. The change that adds them puts the journey in JOURNEYS with its
	// measured duration.
	// prechain-transition spans a platform roll: it seeds on the platform before the scale
	// chain and waits for whoever rolls the platform, so it runs by hand, never in a round.
	nowhere := []string{"cell-operator-rollback", "dp-lens", "dp-memory", "dp-rag", "environment-deletion", "j26", "prechain-transition"}
	var want []string
	specs, err := filepath.Glob(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/*_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs {
		data, err := os.ReadFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range dogfoodLabels.FindAllStringSubmatch(string(data), -1) {
			if !slices.Contains(nowhere, m[1]) {
				want = append(want, m[1])
			}
		}
	}
	slices.Sort(want)
	if got := run.journeys(); !slices.Equal(got, want) {
		t.Errorf("staging runs %v\nwant %v", got, want)
	}
}

// The early access waves journey reads the console's first wave, so it runs only where the
// console's values name one.
func TestTheEarlyAccessWavesJourneyRunsOnlyWhereTheConsoleNamesAFirstWave(t *testing.T) {
	runs := map[string][]string{
		"staging": stagingRun(t).journeys(),
		"preprod": runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}).journeys(),
	}
	wave := regexp.MustCompile(`(?m)^\s*earlyAccessFirstWave:\s*"[a-z0-9][a-z0-9-]*"`)
	for environment, journeys := range runs {
		values, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/values", environment, "loop-console.yaml.gotmpl"))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(journeys, "early-access-waves") && !wave.Match(values) {
			t.Errorf("%s runs early-access-waves, but its console names no first wave", environment)
		}
	}
	if !slices.Contains(runs["staging"], "early-access-waves") {
		t.Error("staging does not run early-access-waves")
	}
}

// Preprod runs what staging runs, less the journeys its settings declare with a reason, and the
// run's log names each one.
func TestPreprodRunsStagingsJourneysLessTheDeclaredOnes(t *testing.T) {
	staging, preprod := stagingRun(t), runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	if preprod.err != nil {
		t.Fatalf("%v\n%s", preprod.err, preprod.out)
	}
	leftOut := regexp.MustCompile(`(?m)^left out on preprod: (\S+): (.+)$`).FindAllStringSubmatch(preprod.evidence, -1)
	got := preprod.journeys()
	for _, m := range leftOut {
		if len(strings.Fields(m[2])) < 5 {
			t.Errorf("%s is left out for %q: say why preprod cannot run it", m[1], m[2])
		}
		got = append(got, m[1])
	}
	slices.Sort(got)
	if !slices.Equal(got, staging.journeys()) {
		t.Errorf("preprod runs or declares %v\nstaging runs %v", got, staging.journeys())
	}
	if len(leftOut) != 8 {
		t.Errorf("preprod leaves out %d journeys, want 8: s3-edge, early-access-waves, openbao-provisioning, cell-identity, cell-barrier, cell-operator-deploy, scale-pause-resume and j13", len(leftOut))
	}
	// Customers and the cells' apps reach their databases through the proxy's load balancers
	// (getloopscale/loop-runtime#732), at names under db.preprod.getloopscale.app.
	if !slices.Contains(preprod.journeys(), "db-entry") ||
		!regexp.MustCompile(`(?m)^LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY=[a-z0-9-]+\.db\.preprod\.getloopscale\.app:5432$`).MatchString(preprod.env) {
		t.Errorf("preprod runs no db-entry, or its apps reach no database entry:\n%s", preprod.env)
	}
	// The pooler presents the entry's public certificate, so db-restore reaches the database
	// at the address the console hands out, as on staging.
	if !slices.Contains(preprod.journeys(), "db-restore") || !strings.Contains(preprod.env, "LOOP_RUNTIME_DOGFOOD_DB_ACCESS=public\n") {
		t.Errorf("preprod restores no customer database, or not through the database entry:\n%s", preprod.env)
	}
	if !strings.Contains(preprod.out, "billing was not run") {
		t.Errorf("a run without billing does not say so where the job shows it:\n%s", preprod.out)
	}
}

// Billing is a run of its own: its journey, and none of the steps, screens and secrets of the rest.
func TestAPreprodBillingRunRunsOnlyItsJourney(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "steps")
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_BILLING=only", "MISSING_SECRET=preprod/validate-",
		"VALIDATE_TOKEN_CMD=tee -a "+marker, "VALIDATE_PLAN_CMD=tee -a "+marker, "VALIDATE_BIND_CMD=tee -a "+marker, "VALIDATE_CLEAR_CMD=tee -a "+marker, "VALIDATE_SCREENS_CMD=tee -a "+marker)
	if run.err != nil || run.groups != "validate: j13\n" {
		t.Errorf("want j13 alone: %v %q\n%s", run.err, run.groups, run.out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a billing run seeded identities, set a plan, bound the fixture, deleted projects or opened the screens")
	}
	if strings.Contains(run.kubectl, "kind: Pod") || strings.Contains(run.kubectl, "cell-0") {
		t.Errorf("a billing run needs no database client and no cell:\n%s", run.kubectl)
	}
	if !strings.Contains(run.out, "only billing (j13) runs") || strings.Contains(run.out, "left out on preprod") {
		t.Errorf("the run does not say that it is billing alone:\n%s", run.out)
	}
	if !strings.Contains(run.evidence, "a line with ") {
		t.Errorf("the run left no evidence:\n%s", run.evidence)
	}
}

func TestAPreprodBillingRunFailsWithItsJourneyOrWithoutWhatItNeeds(t *testing.T) {
	for _, env := range []string{"FAIL_SUITE=FAIL", "WEBHOOK=disabled", "MISSING_SECRET=preprod/stripe"} {
		if run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_BILLING=only", env); run.err == nil {
			t.Errorf("a billing run with %s exited 0:\n%s", env, run.out)
		}
	}
}

func TestBillingRefusesAnyOtherValue(t *testing.T) {
	for _, value := range []string{"on", "yes"} {
		run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_BILLING="+value)
		var exit *exec.ExitError
		if !errors.As(run.err, &exit) || exit.ExitCode() != 2 || run.groups != "" {
			t.Errorf("VALIDATE_BILLING=%s was accepted: %v\n%s", value, run.err, run.out)
		}
	}
}

// A variable left over from a staging run reaches no preprod run.
func TestAPreprodRunReadsNoStagingAddress(t *testing.T) {
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA},
		"LOOP_RUNTIME_DOGFOOD_CLOUD_URL=https://cloud.staging.getloopscale.com",
		"LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO=getloopscale/staging-fixture-app",
		"LOOP_RUNTIME_DOGFOOD_STRIPE_FILE=/etc/loop-runtime-staging/stripe.json",
		"DEPLOY_STATE_DIR=/var/lib/loop-runtime-staging/deploy")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if strings.Contains(run.env, "staging") || !strings.Contains(run.env, "https://cloud.preprod.getloopscale.com") {
		t.Errorf("the suite ran with:\n%s", run.env)
	}
	if !strings.Contains(run.env, "LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS=169.254.169.254:80 10.50.0.2:53 172.20.0.1:443\n") {
		t.Errorf("the sandbox journey does not probe the API of its own cluster:\n%s", run.env)
	}
}

// Every variable one environment sets, the other sets too, and the suite gets them all: one
// that is missing would leave the suite on a default.
func TestTheEnvironmentsSetTheSameVariablesAndTheSuiteGetsThem(t *testing.T) {
	names := func(environment string) []string {
		data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/environments", environment+".sh"))
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, m := range regexp.MustCompile(`(?m)(?:^| )(LOOP_RUNTIME_DOGFOOD_[A-Z0-9_]+)=`).FindAllStringSubmatch(string(data), -1) {
			found = append(found, m[1])
		}
		slices.Sort(found)
		return slices.Compact(found)
	}
	staging, preprod := names("staging"), names("preprod")
	if !slices.Equal(staging, preprod) {
		t.Errorf("staging sets %v\npreprod sets %v", staging, preprod)
	}
	run := stagingRun(t)
	for _, name := range staging {
		if !regexp.MustCompile(`(?m)^` + name + `=.`).MatchString(run.env) {
			t.Errorf("the suite runs on staging without %s:\n%s", name, run.env)
		}
	}
}

func TestAPreprodRunNamesWhatIsMissingBeforeAnyJourney(t *testing.T) {
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "MISSING_SECRET=validate-dns-token", "MISSING_CONTEXT=cell-1")
	if run.err == nil || run.groups != "" {
		t.Fatalf("the run went on: %v\n%s", run.err, run.out)
	}
	for _, want := range []string{"the secret loop-runtime/preprod/validate-dns-token", "the API of cell-1"} {
		if !strings.Contains(run.out, want) {
			t.Errorf("the refusal does not name %q:\n%s", want, run.out)
		}
	}
}

// A rule file the store does not load is an alert nobody hears about (#600).
func TestAPreprodRunRefusesAStoreWithoutEveryAlertOfTheCommit(t *testing.T) {
	const alert = "LoopRuntimePolicyControllerDown"
	for name, c := range map[string]struct{ rules, want string }{
		"one is missing":      {`del(.data.groups[].rules[] | select(.name == "` + alert + `"))`, "not loaded: " + alert},
		"one lost its level":  {`(.data.groups[].rules[] | select(.name == "` + alert + `") | .labels.severity) = "info"`, "not loaded: " + alert},
		"one is left over":    {`.data.groups[0].rules += [{"type":"alerting","name":"RemovedLongAgo","labels":{},"health":"ok"}]`, "not in the commit: RemovedLongAgo"},
		"one cannot evaluate": {`(.data.groups[].rules[] | select(.name == "` + alert + `") | .health) = "err"`, "cannot be evaluated: " + alert},
		"no answer":           {`empty`, "could not be read"},
	} {
		run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "STORE_RULES="+c.rules)
		if run.err == nil || run.groups != "" {
			t.Errorf("%s: the run went on: %v\n%s", name, run.err, run.out)
		}
		if !strings.Contains(run.out, c.want) {
			t.Errorf("%s: the refusal does not say %q:\n%s", name, c.want, run.out)
		}
	}
}

// The App of preprod deploys the fixture and nothing else of the organization.
func TestAPreprodRunRefusesAnAppThatReachesMoreOrLessThanTheFixture(t *testing.T) {
	const settings = "https://github.com/organizations/getloopscale/settings/installations/7"
	for name, c := range map[string]struct {
		env  string
		want []string
	}{
		"not installed":  {"APP_NOT_INSTALLED=yes", []string{"not installed on getloopscale/preprod-fixture-app"}},
		"one more":       {`APP_REACHES={"total_count":2,"repositories":[{"full_name":"getloopscale/preprod-fixture-app"},{"full_name":"getloopscale/other"}]}`, []string{"reaches 2 repositories", settings}},
		"another one":    {`APP_REACHES={"total_count":1,"repositories":[{"full_name":"getloopscale/other"}]}`, []string{"does not reach", settings}},
		"no list at all": {`APP_REACHES={"message":"Bad credentials"}`, []string{"could not be read"}},
	} {
		run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, c.env)
		if run.err == nil || run.groups != "" {
			t.Errorf("%s: the run went on: %v\n%s", name, run.err, run.out)
		}
		for _, want := range c.want {
			if !strings.Contains(run.out, want) {
				t.Errorf("%s: the refusal does not say %q:\n%s", name, want, run.out)
			}
		}
		if strings.Contains(run.out, "getloopscale/other") || strings.Contains(run.out, "ghs_stand_in") {
			t.Errorf("%s: the log names another repository or the token:\n%s", name, run.out)
		}
	}
}

// Preprod posts no status, so its exit code carries the screens too.
func TestAPreprodRunFailsWhenTheJourneysOrTheScreensFail(t *testing.T) {
	for name, env := range map[string]string{"journeys": "FAIL_SUITE=FAIL", "screens": "VALIDATE_SCREENS_CMD=false"} {
		if run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, env); run.err == nil {
			t.Errorf("a run whose %s failed exited 0:\n%s", name, run.out)
		}
	}
}

func TestAPreprodRunLeavesEvidenceWithoutSecretsAndNoDatabaseClient(t *testing.T) {
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	if !strings.Contains(run.evidence, "a line with [redacted]") || strings.Contains(run.evidence, "a-secret-of-the-environment") {
		t.Errorf("the evidence is not redacted:\n%s", run.evidence)
	}
	if !strings.Contains(run.kubectl, "kind: Pod") || !strings.Contains(run.kubectl, "delete pod validate-sql") {
		t.Errorf("the database client was not started and deleted:\n%s", run.kubectl)
	}
}

// A run stopped by its time limit keeps what had already passed: each group's output used to reach
// the log only once every group had ended.
func TestAPreprodRunStoppedHalfwayKeepsWhatItHad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The first group ends. The second passes one spec and then stops the whole run, as timeout
	// does: it signals every process of the run's group.
	group := write("group", `case "$1" in
  sample:*) echo "Sample [live, dogfood, j06]"; echo "• [1.000 seconds]" ;;
  pair:*)
    for _ in $(seq 100); do [[ ! -s "$JOURNEY_GROUPS_WORK_DIR/0.result" ]] || break; sleep 0.1; done
    echo "Pair with a-secret-of-the-environment"; echo "• [2.000 seconds]"
    kill -TERM -- "-$(ps -o pgid= $$ | tr -d ' ')"; sleep 60 ;;
  validate:*) sleep 60 ;;
esac`)
	suite := write("suite", `export JOURNEY_GROUPS_MAX_PARALLEL=2
bash `+filepath.Join(repoRoot(), "infra/staging/journey-groups.sh")+" "+group+` "${JOURNEY_GROUPS[@]}"`)
	screens := write("screens", `echo "  ✓  1 Overview"; sleep 60`)
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_SUITE_CMD=source "+suite, "VALIDATE_SCREENS_CMD="+screens)
	if run.err == nil {
		t.Fatalf("a stopped run exited 0:\n%s", run.out)
	}
	for _, want := range []string{"Sample [live, dogfood, j06]", "Pair with [redacted]", "stopped before its end: 2 specs had passed and 0 had failed",
		"groups that ended: sample", "cut short: pair", "never started: validate"} {
		if !strings.Contains(run.evidence, want) {
			t.Errorf("the evidence lacks %q:\n%s", want, run.evidence)
		}
	}
	if strings.Contains(run.evidence, "a-secret-of-the-environment") {
		t.Errorf("the evidence of a stopped run is not redacted:\n%s", run.evidence)
	}
}

// playwrightContainer stands in for docker run of the screen pass's Playwright image, with the
// ownership the real one gives what it writes. Without --user the container runs as root, and
// the runner's user cannot remove what root wrote in the bound /work: a directory it cannot
// write stands in for that. As another user with no HOME of its own, npm ci fails to make its
// cache where HOME points, which for a uid the image does not know is /, as in the image.
const playwrightContainer = `user="" home=/ work=""
mounts=()
while (( $# )); do
  case "$1" in
    --user | -u) user=$2; shift ;;
    -e) [[ "$2" != HOME=* ]] || home=${2#HOME=}; shift ;;
    -v) mounts+=("$2"); shift ;;
  esac
  shift
done
echo ran >>"$RECORD/docker"
# host_of <path in the container>: the host path of a writable bind that holds it.
host_of() {
  local m
  for m in "${mounts[@]}"; do
    IFS=: read -r host inside mode <<<"$m"
    [[ "$mode" != ro ]] || continue
    [[ "$1" == "$inside" || "$1" == "$inside"/* ]] && { echo "$host${1#"$inside"}"; return 0; }
  done
  return 1
}
work=$(host_of /work) || { echo "no writable /work" >&2; exit 1; }
if [[ "$user" != "$(id -u):$(id -g)" ]]; then
  mkdir -p "$work/node_modules/playwright/lib" && echo x >"$work/node_modules/playwright/lib/errorContext.js"
  chmod 555 "$work/node_modules/playwright/lib" "$work/node_modules/playwright"
  echo '{}' >"$work/report.json"
  exit 0
fi
cache=$(host_of "$home") || { echo "npm error EACCES: permission denied, mkdir '$home/.npm'" >&2; exit 1; }
mkdir -p "$cache/.npm/_cacache" "$work/node_modules/playwright/lib" && echo x >"$work/node_modules/playwright/lib/errorContext.js"
echo '{}' >"$work/report.json"
`

// #1039: the Playwright container wrote node_modules and test-results as root into the run's
// state, and the run then failed to clean up after itself. It runs as the runner's user, with a
// HOME it can write, so the run removes everything the pass left.
func TestAPreprodRunRemovesWhatTheScreenPassWrote(t *testing.T) {
	double := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(double, []byte("#!/usr/bin/env bash\n"+playwrightContainer), 0o755); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(session, []byte("a-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_SCREENS_CMD=run_screens",
		"DOCKER_DOUBLE="+double, "VALIDATE_CHECKOUT="+seedCheckout(t))
	state := filepath.Join(run.dir, "validate-state")
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", state).Run() })
	if !strings.Contains(readOrEmpty(filepath.Join(run.dir, "docker")), "ran") {
		t.Fatalf("the screen pass never started its container:\n%s", run.out)
	}
	if run.err != nil {
		t.Errorf("the run failed: %v\n%s", run.err, run.out)
	}
	if strings.Contains(run.out, "could not clean up after itself") {
		t.Errorf("the run could not remove what the screen pass wrote:\n%s", run.out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("the run left its state behind (%v):\n%s", err, run.out)
	}
}

func readOrEmpty(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// The screen pass has no address of its own to fall back to.
func TestTheScreenPassNamesNoEnvironment(t *testing.T) {
	for _, name := range []string{"screens.spec.mjs", "pillars.json"} {
		data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens", name))
		if err != nil {
			t.Fatal(err)
		}
		if found := regexp.MustCompile(`[a-z-]+\.(staging|preprod)\.getloopscale|staging-validate[a-z-]*@`).FindString(string(data)); found != "" {
			t.Errorf("%s names %s: the environment's addresses come from validate.sh", name, found)
		}
	}
}

// The staging console account, admin@getloopscale.com, is seeded on every run from the
// password file on the host, so the nightly rebuild no longer deletes it for good (#706).
// The password reaches the seed as a path: never in its arguments, its environment or a log.
func TestStagingSeedsTheConsoleAccountFromThePasswordFile(t *testing.T) {
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "staging-admin-password")
	if err := os.WriteFile(password, []byte("pw-that-must-stay-in-the-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkout := seedCheckout(t)

	run := runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, "DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_STATUS_TOKEN_FILE="+token, "VALIDATE_TOKEN_CMD=seed_token", "VALIDATE_CHECKOUT="+checkout,
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE="+password)

	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	want := "admin@getloopscale.com file=" + password + " password= args=seed admin-loop-runtime-dev\n"
	if !strings.Contains(run.seeds, want) {
		t.Errorf("the console account was not seeded from its password file; seeds:\n%s", run.seeds)
	}
	for _, line := range strings.Split(strings.TrimSpace(run.seeds), "\n") {
		if !strings.HasPrefix(line, "admin@") && !strings.Contains(line, "file= password=set") {
			t.Errorf("a validation identity lost its random password: %s", line)
		}
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state/validate/console-admin/jwt")); err != nil {
		t.Errorf("the console account's session was not exchanged, so it has no team: %v", err)
	}
	for name, text := range map[string]string{"output": run.out, "log": run.stagingLog, "seeds": run.seeds, "suite environment": run.env} {
		if strings.Contains(text, "pw-that-must-stay-in-the-file") {
			t.Errorf("the password is in the %s", name)
		}
	}
}

// seedCheckout is the checkout seed_token runs from: the directory it builds the seed in, and
// the grant script of this commit.
func seedCheckout(t *testing.T) string {
	t.Helper()
	checkout := t.TempDir()
	if err := os.MkdirAll(filepath.Join(checkout, "cmd/loop-runtime-ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	grant, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/grant-early-access.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(checkout, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "infra/staging/grant-early-access.sh"), grant, 0o755); err != nil {
		t.Fatal(err)
	}
	return checkout
}

// seedTokenRun runs a staging validation with the real seed_token and its stand-ins, and
// the console account's password file.
func seedTokenRun(t *testing.T, extraEnv ...string) validateRun {
	t.Helper()
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "staging-admin-password")
	if err := os.WriteFile(password, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkout := seedCheckout(t)
	return runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, append([]string{"DEPLOY_GITHUB_API=" + h.server.URL,
		"DEPLOY_STATUS_TOKEN_FILE=" + token, "VALIDATE_TOKEN_CMD=seed_token", "VALIDATE_CHECKOUT=" + checkout,
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE=" + password}, extraEnv...)...)
}

// loop-console exchanges at most 10 sessions a minute per client address, and the seed
// exchanges one per identity: nine with the console account. A 429 on a slow minute turned
// the validation red; the exchange waits the time the answer names and asks again.
func TestStagingSeedWaitsOutARateLimitedSessionExchange(t *testing.T) {
	run := seedTokenRun(t, "EXCHANGE_429=2")

	if run.err != nil {
		t.Fatalf("two 429 answers failed the run: %v\n%s", run.err, run.out)
	}
	if !strings.Contains(run.out+run.stagingLog, "answered HTTP 429; trying again in 1s") {
		t.Errorf("the run does not say it waited the Retry-After of the answer:\n%s", run.out+run.stagingLog)
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state/validate/console-admin/jwt")); err != nil {
		t.Errorf("the console account got no token after the wait: %v", err)
	}
}

// A rate limit that does not lift fails the seed after a bounded number of tries, and says so.
func TestStagingSeedFailsWhenTheSessionExchangeStaysRateLimited(t *testing.T) {
	run := seedTokenRun(t, "EXCHANGE_429=1000")

	if run.err == nil {
		t.Fatalf("a rate limit that never lifted passed:\n%s", run.out)
	}
	if !strings.Contains(run.out+run.stagingLog, "answered HTTP 429 after 5 attempts") {
		t.Errorf("the failure does not name the status and the attempts:\n%s", run.out+run.stagingLog)
	}
}

// The console admits an account only for an address on its early access list
// (getloopscale/loop-console#844), and the 06:00 rebuild empties that list with the rest. The
// console account is granted on every run, before it is seeded and so before the
// console-admin journey signs in as it (#706).
func TestStagingGrantsTheConsoleAccountBeforeSeedingIt(t *testing.T) {
	run := seedTokenRun(t)

	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	lines := strings.Split(strings.TrimSpace(run.order), "\n")
	grant := slices.Index(lines, "grant "+earlyAccessHash("admin@getloopscale.com"))
	seed := slices.Index(lines, "seed admin@getloopscale.com")
	if grant < 0 || seed < 0 || grant > seed {
		t.Errorf("admin@getloopscale.com is not granted early access before its seed (grant at %d, seed at %d):\n%s", grant, seed, run.order)
	}
	if strings.Contains(run.kubectl, "admin@getloopscale.com") {
		t.Errorf("the address reached kubectl in the clear:\n%s", run.kubectl)
	}
}

// The API adds a user to a team directly only once the user has a row, which the first exchange
// of its session at the console makes; without one it invites the address instead. After the
// 06:00 rebuild the member identity had none, so the Members screen got an invite and never
// saw its row. The seed exchanges the member's session once, right after seeding it, before any
// journey or screen adds it to a team.
func TestStagingSeedExchangesTheMembersSessionRightAfterSeedingIt(t *testing.T) {
	run := seedTokenRun(t)

	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	lines := strings.Split(strings.TrimSpace(run.order), "\n")
	seed := slices.Index(lines, "seed staging-validate-member@getloopscale.com")
	exchange := slices.Index(lines, "exchange "+filepath.Join(run.dir, "state/validate/member"))
	if seed < 0 || exchange != seed+1 {
		t.Fatalf("the member's session is not exchanged right after its seed (seed at %d, exchange at %d):\n%s", seed, exchange, run.order)
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state/validate/member/session")); err != nil {
		t.Errorf("the exchange took the member's session away from where the journeys read it: %v", err)
	}
}

// A member whose session the console refuses to exchange has no row, and every screen and
// journey that adds it to a team would fail later and further from the cause: the seed fails.
func TestStagingSeedFailsWhenTheMembersSessionIsNotExchanged(t *testing.T) {
	run := seedTokenRun(t, "EXCHANGE_429=1000")

	if run.err == nil {
		t.Fatalf("a member session the console never exchanged passed:\n%s", run.out)
	}
	if strings.Contains(run.order, "seed staging-validate-peer@getloopscale.com") {
		t.Errorf("the seed went on to the peer after the member's exchange failed:\n%s", run.order)
	}
}

// Staging points the console-admin journey at the account and its password file on the host.
func TestStagingNamesTheConsoleAccountToTheSuite(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, want := range []string{
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL=admin@getloopscale.com\n",
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE=/etc/loop-runtime-staging/staging-admin-password\n",
	} {
		if !strings.Contains(run.env, want) {
			t.Errorf("the suite runs without %s", want)
		}
	}
}

// Preprod has a console account of its own, as staging does: the run seeds it from the secret
// loop-runtime/preprod/console-admin, the console-admin journey signs in as it, and a person can
// sign in afterwards to look at what the run left. A run without the secret names it.
func TestPreprodNamesTheConsoleAccountToTheSuite(t *testing.T) {
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if !slices.Contains(run.journeys(), "console-admin") {
		t.Errorf("preprod does not run console-admin: %v", run.journeys())
	}
	for _, want := range []string{
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL=admin@getloopscale.com\n",
		"LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE=" + filepath.Join(run.dir, "validate-secrets", "console-admin") + "\n",
	} {
		if !strings.Contains(run.env, want) {
			t.Errorf("the suite runs on preprod without %s:\n%s", want, run.env)
		}
	}
	missing := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "MISSING_SECRET=preprod/console-admin")
	if missing.err == nil || !strings.Contains(missing.out, "the secret loop-runtime/preprod/console-admin") {
		t.Errorf("a run without the console account's secret went on or did not name it: %v\n%s", missing.err, missing.out)
	}
}

// The app lifecycle journey checks that a tenant app cannot reach the database pooler inside
// the network. Where the pooler sits differs: staging's Traefik publishes it on a node port of
// core, and preprod's pods have VPC addresses and no such node port. Each environment names its
// own, so the journey never guesses.
func TestEachEnvironmentNamesWhereTheTenantAppMustNotReachThePooler(t *testing.T) {
	staging, preprod := stagingRun(t), runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	for _, c := range []struct {
		name string
		run  validateRun
		want string
	}{
		{"staging", staging, "LOOP_RUNTIME_DOGFOOD_POOLER_TARGET=traefik-node-port\n"},
		{"preprod", preprod, "LOOP_RUNTIME_DOGFOOD_POOLER_TARGET=pooler-pod\n"},
	} {
		if c.run.err != nil {
			t.Fatalf("%s: %v\n%s", c.name, c.run.err, c.run.out)
		}
		if !strings.Contains(c.run.env, c.want) {
			t.Errorf("the suite runs on %s without %s:\n%s", c.name, strings.TrimSpace(c.want), c.run.env)
		}
	}
}

// The app lifecycle journey checks its canary takes the pauses the API renders. Each
// environment hands it the share its API is configured with: staging's own value from its API
// values, and preprod the full pauses production runs.
func TestEachEnvironmentTellsTheJourneyTheCanaryPausesItsAPIRenders(t *testing.T) {
	stagingValue := canaryPausePercentsIn(t, "infra", "helmfile", "values", "staging", "loop-runtime-api.yaml.gotmpl")
	if len(stagingValue) != 1 {
		t.Fatalf("the staging API values set loopRuntimeCanaryPausePercent %d times, want once", len(stagingValue))
	}
	staging, preprod := stagingRun(t), runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	for _, c := range []struct {
		name string
		run  validateRun
		want string
	}{
		{"staging", staging, "LOOP_RUNTIME_DOGFOOD_CANARY_PAUSE_PERCENT=" + stagingValue[0] + "\n"},
		{"preprod", preprod, "LOOP_RUNTIME_DOGFOOD_CANARY_PAUSE_PERCENT=100\n"},
	} {
		if c.run.err != nil {
			t.Fatalf("%s: %v\n%s", c.name, c.run.err, c.run.out)
		}
		if !strings.Contains(c.run.env, c.want) {
			t.Errorf("the suite runs on %s without %s:\n%s", c.name, strings.TrimSpace(c.want), c.run.env)
		}
	}
}

// The s3-upload journey sends a presigned GET that names another AWS API, and what answers
// depends on what serves the S3 host: staging's edge in front of the emulator, or Amazon S3.
func TestEachEnvironmentNamesWhatServesItsS3Host(t *testing.T) {
	staging, preprod := stagingRun(t), runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	for _, c := range []struct {
		name string
		run  validateRun
		want string
	}{
		{"staging", staging, "LOOP_RUNTIME_DOGFOOD_S3_ORIGIN=emulator-edge\n"},
		{"preprod", preprod, "LOOP_RUNTIME_DOGFOOD_S3_ORIGIN=amazon-s3\n"},
	} {
		if c.run.err != nil {
			t.Fatalf("%s: %v\n%s", c.name, c.run.err, c.run.out)
		}
		if !strings.Contains(c.run.env, c.want) {
			t.Errorf("the suite runs on %s without %s:\n%s", c.name, strings.TrimSpace(c.want), c.run.env)
		}
	}
}

// The sandbox journey compares the driver loop-console's sandbox service reports with the one
// the environment names, and that one is the driver the environment deploys.
func TestEachEnvironmentNamesTheSandboxDriverItDeploys(t *testing.T) {
	read := func(path string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(), path))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	deployed := func(path, pattern string) string {
		m := regexp.MustCompile(pattern).FindStringSubmatch(read(path))
		if m == nil {
			t.Fatalf("%s names no sandbox driver", path)
		}
		return m[1]
	}
	staging, preprod := stagingRun(t), runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA})
	for _, c := range []struct {
		name   string
		run    validateRun
		driver string
	}{
		{"staging", staging, deployed("infra/staging/sandbox/compose.yaml", `(?m)^\s+LOOPSANDBOX_DRIVER: (\S+)$`)},
		{"preprod", preprod, deployed("infra/helmfile/values/preprod/loopsandbox.yaml.gotmpl", `(?m)^driver: (\S+)$`)},
	} {
		if c.run.err != nil {
			t.Fatalf("%s: %v\n%s", c.name, c.run.err, c.run.out)
		}
		want := "LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER=" + c.driver + "\n"
		if !strings.Contains(c.run.env, want) {
			t.Errorf("%s deploys the %s driver, and the suite runs without %s:\n%s", c.name, c.driver, strings.TrimSpace(want), c.run.env)
		}
	}
}

// The database entry journey tries one tenant's credential on another tenant's database, so
// the run seeds a second identity with a team of its own and hands its session to the suite.
func TestValidateSeedsAPeerTenantForTheDatabaseEntry(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, want := range []string{"LOOP_RUNTIME_DOGFOOD_PEER_SESSION_PATH=", "LOOP_RUNTIME_DOGFOOD_PEER_EMAIL="} {
		if !strings.Contains(run.env, want) {
			t.Errorf("the suite runs without %s:\n%s", want, run.env)
		}
	}
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `seed_identity "$LOOP_RUNTIME_DOGFOOD_PEER_EMAIL" "$PEER_SESSION"`) {
		t.Error("seed_token does not seed the peer identity")
	}
}

// python39Shim runs a python3 command line (-I, then -c CODE, - or a script) without the
// Python 3.10 additions the validation's scripts could reach for.
const python39Shim = `import collections, runpy, sys
del collections.Counter.total
args = sys.argv[1:]
while args and args[0] == "-I":
    args = args[1:]
if args[0] == "-c":
    sys.argv = ["-c"] + args[2:]
    exec(compile(args[1], "<string>", "exec"), {"__name__": "__main__"})
elif args[0] == "-":
    sys.argv = ["-"] + args[1:]
    exec(compile(sys.stdin.read(), "<stdin>", "exec"), {"__name__": "__main__"})
else:
    sys.argv = args
    runpy.run_path(args[0], run_name="__main__")
`

// A group refused for the deadline never ran: a run stopped later lists it as never started, not
// as ended.
func TestAStoppedRunListsAGroupRefusedForTheDeadlineAsNeverStarted(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The third group is recorded as far longer than the deadline allows; the second stops the
	// whole run once that refusal was written.
	group := write("group", `case "$1" in
  sample:*) echo "Sample [live, dogfood, j06]"; echo "• [1.000 seconds]" ;;
  pair:*)
    for _ in $(seq 100); do [[ ! -e "$JOURNEY_GROUPS_WORK_DIR/2.out" ]] || break; sleep 0.1; done
    kill -TERM -- "-$(ps -o pgid= $$ | tr -d ' ')"; sleep 60 ;;
  *) sleep 60 ;;
esac`)
	suite := write("suite", `export JOURNEY_GROUPS_MAX_PARALLEL=2
export JOURNEY_GROUPS_DURATIONS="$RECORD/durations.json" JOURNEY_GROUPS_DEADLINE=$(( $(date +%s) + 1000 ))
printf '%s\n' "${JOURNEY_GROUPS[@]}" | jq -R . | jq -s 'to_entries | map({key: .value, value: {seconds: (if .key == 2 then 100000 else 1 end)}}) | {groups: from_entries}' >"$JOURNEY_GROUPS_DURATIONS"
bash `+filepath.Join(repoRoot(), "infra/staging/journey-groups.sh")+" "+group+` "${JOURNEY_GROUPS[@]}"`)
	run := runValidate(t, "infra/preprod/validate.sh", []string{validatedSHA}, "VALIDATE_SUITE_CMD=source "+suite, "VALIDATE_SCREENS_CMD=true")
	if run.err == nil {
		t.Fatalf("a stopped run exited 0:\n%s", run.out)
	}
	ended := regexp.MustCompile(`groups that ended: (.*)`).FindStringSubmatch(run.evidence)
	never := regexp.MustCompile(`never started: (.*)`).FindStringSubmatch(run.evidence)
	if ended == nil || never == nil {
		t.Fatalf("the evidence has no summary of the groups:\n%s", run.evidence)
	}
	if strings.Contains(ended[1], "validate: app-lifecycle") || !strings.Contains(never[1], "validate: app-lifecycle") {
		t.Errorf("the group refused for the deadline is listed as ended (%s), not as never started (%s)", ended[1], never[1])
	}
}
