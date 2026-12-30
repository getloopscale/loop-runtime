// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// infra/validate/validate.sh is run against a GitHub served by the test, with a token
// command and a suite command that stand in for the Kratos seed and the dogfood suite.

const validatedSHA = "0123456789abcdef0123456789abcdef01234567"

type validateHarness struct {
	t         *testing.T
	github    *fakeGitHub
	server    *httptest.Server
	state     string
	tokenExit string
	planExit  string
	bindExit  string
	suiteExit string
	suiteOut  string
	// screensExit is the exit code of the fake screen pass (#414).
	screensExit string
	// extraEnv is appended to the environment of validate.sh.
	extraEnv []string
	// suiteBody and screensBody, when set, replace the fake suite's and the fake screen
	// pass's scripts.
	suiteBody, screensBody string
}

func newValidateHarness(t *testing.T) *validateHarness {
	t.Helper()
	for _, tool := range []string{"curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("infra/validate/validate.sh needs %s on PATH: %v", tool, err)
		}
	}
	h := &validateHarness{t: t, state: filepath.Join(t.TempDir(), "state"), tokenExit: "0", planExit: "0", bindExit: "0", suiteExit: "0", screensExit: "0"}
	h.github = &fakeGitHub{published: map[string]bool{}, committed: time.Now()}
	h.server = httptest.NewServer(h.github)
	t.Cleanup(h.server.Close)
	return h
}

func (h *validateHarness) script(name, body string) string {
	h.t.Helper()
	path := filepath.Join(h.t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func (h *validateHarness) validate(args ...string) (string, error) {
	h.t.Helper()
	token := filepath.Join(h.t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	// The fake token command writes the token where the suite is told to read it; the
	// fake suite records the variables it ran with.
	tokenCmd := h.script("token", fmt.Sprintf("echo seeded-token > \"$LOOP_RUNTIME_DOGFOOD_JWT_PATH\"\nexit %s\n", h.tokenExit))
	planCmd := h.script("plan", fmt.Sprintf("echo \"plan set for the tenant of $(cat \"$LOOP_RUNTIME_DOGFOOD_JWT_PATH\")\"\nexit %s\n", h.planExit))
	bindCmd := h.script("bind", fmt.Sprintf("echo \"installation bound for the tenant of $(cat \"$LOOP_RUNTIME_DOGFOOD_JWT_PATH\")\"\nexit %s\n", h.bindExit))
	suiteBody := h.suiteBody
	if suiteBody == "" {
		suiteBody = fmt.Sprintf("echo \"jwt=$(cat \"$LOOP_RUNTIME_DOGFOOD_JWT_PATH\") deep=$LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL cloud=$LOOP_RUNTIME_DOGFOOD_CLOUD_URL member_session=$LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH\"\nprintf '%%s' %q\nexit %s\n", h.suiteOut, h.suiteExit)
	}
	suiteCmd := h.script("suite", suiteBody)
	screensBody := h.screensBody
	if screensBody == "" {
		screensBody = fmt.Sprintf("echo \"screens session=$LOOP_RUNTIME_DOGFOOD_SESSION_PATH\"\nexit %s\n", h.screensExit)
	}
	screensCmd := h.script("screens", screensBody)
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/validate.sh")}, args...)...)
	cmd.Env = append(os.Environ(),
		"DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_STATE_DIR="+h.state,
		"DEPLOY_STATUS_TOKEN_FILE="+token,
		"VALIDATE_CHECKOUT="+h.t.TempDir(),
		"VALIDATE_TOKEN_CMD="+tokenCmd,
		"VALIDATE_PLAN_CMD="+planCmd,
		"VALIDATE_BIND_CMD="+bindCmd,
		"VALIDATE_CLEAR_CMD=true",
		"VALIDATE_SUITE_CMD="+suiteCmd,
		"VALIDATE_SCREENS_CMD="+screensCmd,
		// staging's check of the host's OpenAI key (alarm.sh check-openai-key) passes.
		"VALIDATE_ALARM_SCRIPT="+h.script("alarm", "exit 0\n"),
	)
	cmd.Env = append(cmd.Env, h.extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// validateStatuses are the staging/validate statuses posted, in order; the screen pass
// posts its own context (#414).
func (h *validateHarness) validateStatuses() []string {
	var out []string
	for _, c := range h.github.contexts() {
		if strings.HasPrefix(c, "staging/validate=") {
			out = append(out, c)
		}
	}
	return out
}

func (h *validateHarness) log() string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.state, "logs", validatedSHA+".validate.log"))
	if err != nil {
		h.t.Fatalf("no validation log: %v", err)
	}
	return string(data)
}

func TestStagingValidateReportsSuccessWhenTheJourneysPass(t *testing.T) {
	h := newValidateHarness(t)

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=success" {
		t.Errorf("statuses %s, want pending then success", got)
	}
	for _, s := range h.github.statuses {
		if s["sha"] != validatedSHA {
			t.Errorf("status posted on %s, want %s", s["sha"], validatedSHA)
		}
	}
}

func TestStagingValidatePointsTheSuiteAtStagingWithTheSeededToken(t *testing.T) {
	h := newValidateHarness(t)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}

	log := h.log()
	for _, want := range []string{
		"jwt=seeded-token",
		"deep=https://api.staging.getloopscale.com/api/v1/health/deep",
		"cloud=https://cloud.staging.getloopscale.com",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the suite did not run with %s; log:\n%s", want, log)
		}
	}
}

func TestStagingValidateReportsFailureWhenAJourneyFails(t *testing.T) {
	h := newValidateHarness(t)
	h.suiteExit = "1"
	h.suiteOut = "  [FAIL] J-18 Status + Health deep health probe\n"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed suite exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if last := h.github.statuses[len(h.github.statuses)-1]["description"]; !strings.Contains(last, "1 staging journey specs failed") {
		t.Errorf("the failure says %q, want the count of failed specs", last)
	}
	if !strings.Contains(h.log(), "[FAIL] J-18") {
		t.Errorf("the log does not keep the suite's output")
	}
}

func TestStagingValidateReportsFailureWhenTheIdentityCannotBeSeeded(t *testing.T) {
	h := newValidateHarness(t)
	h.tokenExit = "1"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed seed exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
}

// A tenant starts on Starter, whose 50 builds a month the journeys use up in a day of
// deploys. From then on every build was refused with HTTP 402 and the validation of a
// healthy staging failed, so the run puts its tenant on a larger plan first.
func TestStagingValidateSetsThePlanOfItsTenantBeforeTheJourneys(t *testing.T) {
	h := newValidateHarness(t)

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	log := h.log()
	plan, suite := strings.Index(log, "plan set for the tenant of seeded-token"), strings.Index(log, "jwt=seeded-token")
	if plan < 0 || suite < 0 || plan > suite {
		t.Errorf("the plan step must run with the seeded token and before the suite; log:\n%s", log)
	}
}

func TestStagingValidateReportsFailureWhenThePlanCannotBeSet(t *testing.T) {
	h := newValidateHarness(t)
	h.planExit = "1"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed plan step exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if strings.Contains(h.log(), "jwt=seeded-token") {
		t.Errorf("the suite ran on a tenant whose plan was not set; log:\n%s", h.log())
	}
}

func TestStagingValidateKeepsTheStatusDescriptionWithinGitHubsLimit(t *testing.T) {
	h := newValidateHarness(t)
	h.suiteExit = "1"
	h.suiteOut = strings.Repeat("  [FAIL] a journey\n", 1000)

	_, _ = h.validate(validatedSHA)

	for _, s := range h.github.statuses {
		if len(s["description"]) > 140 {
			t.Errorf("description of %d characters: GitHub refuses more than 140", len(s["description"]))
		}
	}
}

func TestStagingValidateRefusesAnArgumentThatIsNotACommit(t *testing.T) {
	h := newValidateHarness(t)

	out, err := h.validate("develop")

	if err == nil || !strings.Contains(out, "usage") {
		t.Fatalf("got %v: %s", err, out)
	}
	if statuses := h.github.contexts(); len(statuses) != 0 {
		t.Errorf("posted %v for no commit", statuses)
	}
}

func TestStagingValidateFailsAJourneyFilterThatSelectsNothing(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "-ginkgo.fail-on-empty") {
		t.Errorf("the suite runs without -ginkgo.fail-on-empty: a filter that selects no spec would pass")
	}
}

func TestStagingDeployUnitLeavesTimeForThePlatformSync(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/systemd/loop-runtime-staging-deploy.service"))
	if err != nil {
		t.Fatal(err)
	}
	// A platform sync took up to 2049 s from 2026-12-19 to 2026-12-22; the validation has a unit
	// of its own (#1123).
	if !strings.Contains(string(data), "TimeoutStartSec=60min") {
		t.Errorf("loop-runtime-staging-deploy.service does not allow 60 minutes for a platform sync")
	}
}

// A test binary prints a passing suite's output only with -test.v, so without it a green
// validate log holds no Ginkgo summary, and nothing on the host says how many journeys ran.
func TestTheValidateSuiteLogsItsSummaryWhenItPasses(t *testing.T) {
	body := runGroupBody(t)
	if !regexp.MustCompile(`-test\.v( |$)`).MatchString(body) {
		t.Errorf("run_group runs the suite without -test.v:\n%s", body)
	}
}

// runGroupBody is the run_group function of infra/validate/validate.sh, which runs one group
// of journeys with the suite run_suite built.
func runGroupBody(t *testing.T) string {
	t.Helper()
	script, _ := validateScript(t)
	body := regexp.MustCompile(`(?s)run_group\(\) \{.*?\n\}`).FindString(script)
	if body == "" {
		t.Fatal("no run_group in infra/validate/validate.sh")
	}
	return body
}

// validateScript is infra/validate/validate.sh, and runSuiteBody its run_suite function.
func validateScript(t *testing.T) (script, runSuiteBody string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script = string(data)
	start := strings.Index(script, "run_suite() {")
	if start < 0 {
		t.Fatal("no run_suite in infra/validate/validate.sh")
	}
	end := strings.Index(script[start:], "\n}")
	if end < 0 {
		t.Fatal("run_suite in infra/validate/validate.sh has no end")
	}
	return script, script[start : start+end]
}

// The journeys used to read lists and health only: none deployed an app, so staging
// went green while secrets, scaling, runtime logs and metrics were broken (#86). The
// app lifecycle journey deploys one, and it runs only if JOURNEYS selects its label and
// a spec carries that label.
func TestStagingValidateSelectsTheAppLifecycleJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "app-lifecycle" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select app-lifecycle, so no journey deploys an app", journeys[1])
	}

	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the app lifecycle journey: %v", err)
	}
	if !regexp.MustCompile(`Label\([^)]*"app-lifecycle"`).Match(spec) {
		t.Error("journey_app_lifecycle_live_test.go carries no app-lifecycle label: the filter would select nothing of it")
	}
	if !strings.HasPrefix(string(spec), "// SPDX") || !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_app_lifecycle_live_test.go is not gated by the live build tag")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the app lifecycle journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// The journey reads the app's Rollout from the cell that runs it, so the suite needs
// kubectl's environment and the names of the cell contexts.
func TestStagingValidateGivesTheSuiteTheCells(t *testing.T) {
	_, body := validateScript(t)
	if !regexp.MustCompile(`(?m)^\s*kube_env\b`).MatchString(body) {
		t.Errorf("run_suite does not call kube_env, so the suite's kubectl cannot reach the cells:\n%s", body)
	}
	if !regexp.MustCompile(`LOOP_RUNTIME_DOGFOOD_CELL_CONTEXTS=`).MatchString(body) {
		t.Errorf("run_suite does not name the cell contexts in LOOP_RUNTIME_DOGFOOD_CELL_CONTEXTS:\n%s", body)
	}
}

// The app lifecycle journey reads which source archive a build downloaded from the
// build's Workflow, so the suite needs the context of the build cluster.
func TestValidateGivesTheSuiteTheBuildCluster(t *testing.T) {
	_, body := validateScript(t)
	if !regexp.MustCompile(`(?m)^\s*export LOOP_RUNTIME_DOGFOOD_BUILD_CONTEXT=build$`).MatchString(body) {
		t.Errorf("run_suite does not name the build cluster in LOOP_RUNTIME_DOGFOOD_BUILD_CONTEXT:\n%s", body)
	}
}

// The policy probes journey reads every cluster, so the suite needs their contexts, and each
// environment names all five clusters.
func TestValidateGivesTheSuiteEveryCluster(t *testing.T) {
	_, body := validateScript(t)
	if !regexp.MustCompile(`LOOP_RUNTIME_DOGFOOD_CLUSTER_CONTEXTS="\$CLUSTER_CONTEXTS"`).MatchString(body) {
		t.Errorf("run_suite does not name every cluster in LOOP_RUNTIME_DOGFOOD_CLUSTER_CONTEXTS:\n%s", body)
	}
	for _, environment := range []string{"staging", "preprod"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "validate", "environments", environment+".sh"))
		if err != nil {
			t.Fatal(err)
		}
		line := regexp.MustCompile(`(?m)^CLUSTER_CONTEXTS="(?:\$\{VALIDATE_CLUSTER_CONTEXTS:-)?([^"}]*)\}?"$`).FindSubmatch(raw)
		if line == nil {
			t.Errorf("%s.sh sets no CLUSTER_CONTEXTS", environment)
			continue
		}
		for _, cluster := range []string{"core", "build", "cell-0", "cell-1", "secrets"} {
			if !regexp.MustCompile(`(^|\s)` + cluster + `(\s|$)`).Match(line[1]) {
				t.Errorf("%s.sh: CLUSTER_CONTEXTS %q leaves out %s", environment, line[1], cluster)
			}
		}
	}
}

// A build and two rollouts through canary steps take minutes. The suite's go test
// timeout has to hold the journey, and the deploy unit has to hold the suite.
func TestStagingValidateLeavesTimeForTheAppLifecycleJourney(t *testing.T) {
	body := runGroupBody(t)
	timeout := regexp.MustCompile(`-test\.timeout (\d+)m`).FindStringSubmatch(body)
	if timeout == nil {
		t.Fatalf("run_group sets no -test.timeout:\n%s", body)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the app lifecycle journey: %v", err)
	}
	budget := regexp.MustCompile(`journeyBudget\s*=\s*(\d+) \* time\.Minute`).FindSubmatch(spec)
	if budget == nil {
		t.Fatal("journey_app_lifecycle_live_test.go declares no journeyBudget in minutes")
	}
	var suiteMinutes, journeyMinutes int
	fmt.Sscanf(timeout[1], "%d", &suiteMinutes)
	fmt.Sscanf(string(budget[1]), "%d", &journeyMinutes)
	if journeyMinutes+3 > suiteMinutes {
		t.Errorf("the journey may take %d minutes and go test stops the suite at %d: it would be killed without saying which step stopped", journeyMinutes, suiteMinutes)
	}
}

// Shared artifacts are served from a host of their own behind the edge; only a journey
// that opens one from that host shows the edge, the API and the bucket agree.
func TestStagingValidateSelectsTheArtifactsJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "artifacts" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select artifacts, so no deploy proves an artifact opens", journeys[1])
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_artifacts_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the artifacts journey: %v", err)
	}
	if !regexp.MustCompile(`Label\([^)]*"artifacts"`).Match(spec) {
		t.Error("journey_artifacts_live_test.go carries no artifacts label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the artifacts journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// The team roles journey acts as a second identity, a member of the validation team. Its
// Kratos session is seeded with the validation identity's and handed to the suite.
func TestStagingValidateGivesTheSuiteTheMemberSession(t *testing.T) {
	h := newValidateHarness(t)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}

	want := "member_session=" + filepath.Join(h.state, "validate", "member", "session")
	if log := h.log(); !strings.Contains(log, want) {
		t.Errorf("the suite did not run with %s; log:\n%s", want, log)
	}
}

func TestStagingValidateSeedsTheMemberIdentity(t *testing.T) {
	script, _ := validateScript(t)
	start := strings.Index(script, "seed_token() {")
	if start < 0 {
		t.Fatal("no seed_token in infra/validate/validate.sh")
	}
	body := script[start : start+strings.Index(script[start:], "\n}")]
	if !strings.Contains(body, `seed_identity "$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL"`) {
		t.Error("seed_token does not seed the member identity, so the team roles journey has no member to act as")
	}
	if !strings.Contains(body, `"$MEMBER_SESSION"`) {
		t.Error("seed_token does not write the member's session where the suite reads it ($MEMBER_SESSION)")
	}
}

func TestStagingValidateSelectsTheTeamRolesJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "team-roles" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select team-roles, so no deploy proves a member is refused an admin route", journeys[1])
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_team_roles_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the team roles journey: %v", err)
	}
	if !regexp.MustCompile(`Label\([^)]*"team-roles"`).Match(spec) {
		t.Error("journey_team_roles_live_test.go carries no team-roles label: the filter would select nothing of it")
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_team_roles_live_test.go is not gated by the live build tag")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the team roles journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// The early access waves journey runs on every validation: it is the one that proves the
// first wave's limits and the team invites on the deployed console and engine.
func TestStagingValidateSelectsTheEarlyAccessWavesJourney(t *testing.T) {
	_, journeys := journeyGroupFilters(t)
	if !slices.Contains(journeys, "early-access-waves") {
		t.Errorf("JOURNEYS %v does not select early-access-waves", journeys)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_early_access_waves_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the early access waves journey: %v", err)
	}
	if !regexp.MustCompile(`Label\([^)]*"early-access-waves"`).Match(spec) {
		t.Error("journey_early_access_waves_live_test.go carries no early-access-waves label: the filter would select nothing of it")
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_early_access_waves_live_test.go is not gated by the live build tag")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the early access waves journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// journeyGroup is one line of JOURNEY_GROUPS: the identity it acts as and its labels.
type journeyGroup struct {
	identity string
	labels   []string
}

// journeyGroupFilters are the groups of JOURNEY_GROUPS in validate.sh, one per line, and
// the labels of JOURNEYS.
func journeyGroupFilters(t *testing.T) (groups []journeyGroup, journeys []string) {
	t.Helper()
	script, _ := validateScript(t)
	m := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	for _, label := range strings.Split(m[1], "||") {
		journeys = append(journeys, strings.TrimSpace(label))
	}
	g := regexp.MustCompile(`(?s)\nJOURNEY_GROUPS=\(\n(.*?)\n\)`).FindStringSubmatch(script)
	if g == nil {
		t.Fatal("infra/validate/validate.sh declares no JOURNEY_GROUPS array")
	}
	for _, line := range strings.Split(g[1], "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		identity, filter, ok := strings.Cut(strings.Trim(line, `"`), ": ")
		if !ok {
			t.Fatalf("JOURNEY_GROUPS line %q is not \"<identity>: <label filter>\"", line)
		}
		g := journeyGroup{identity: identity}
		for _, label := range strings.Split(filter, "||") {
			g.labels = append(g.labels, strings.TrimSpace(label))
		}
		groups = append(groups, g)
	}
	return groups, journeys
}

// The groups split JOURNEYS: every journey runs in exactly one group, and no group runs a
// journey JOURNEYS leaves out. A journey dropped from every group would pass unseen.
func TestStagingValidateJourneyGroupsSplitTheJourneys(t *testing.T) {
	groups, journeys := journeyGroupFilters(t)
	if len(groups) < 2 {
		t.Fatalf("JOURNEY_GROUPS has %d groups: the journeys still run one after another", len(groups))
	}
	seen := map[string]int{}
	for _, g := range groups {
		for _, label := range g.labels {
			seen[label]++
		}
	}
	for _, j := range journeys {
		if seen[j] != 1 {
			t.Errorf("journey %s runs in %d groups, want exactly 1", j, seen[j])
		}
		delete(seen, j)
	}
	for label := range seen {
		t.Errorf("a group runs %s, which JOURNEYS does not select", label)
	}
}

// Journeys that share a project run in the same group, one after the other: the sample
// project's journeys push to one fixture repository, app-lifecycle deletes the project j10,
// j11 and j14 use, and db-entry and db-restore change the team's one database.
func TestStagingValidateKeepsJourneysThatShareAProjectInOneGroup(t *testing.T) {
	groups, _ := journeyGroupFilters(t)
	together := [][]string{
		{"j06", "j08", "j09", "j17", "j19", "j20", "j21", "j23", "j25", "webhook-inbox"},
		{"app-lifecycle", "j10", "j11", "j14"},
		{"db-entry", "db-restore"},
	}
	groupOf := map[string]int{}
	for i, g := range groups {
		for _, label := range g.labels {
			groupOf[label] = i
		}
	}
	for _, set := range together {
		for _, label := range set[1:] {
			if groupOf[label] != groupOf[set[0]] {
				t.Errorf("%s and %s run in different groups, side by side, on shared state", set[0], label)
			}
		}
	}
}

// The journeys that deploy apps run on different identities, or one after another in one
// group, so two groups never deploy to one project at the same time. Two projects of one
// team deploying at once is the gitops-pair journey's own subject (#447).
func TestStagingValidateRunsOneDeployingGroupPerIdentity(t *testing.T) {
	groups, _ := journeyGroupFilters(t)
	deploying := map[string]bool{"app-lifecycle": true, "j09": true, "j23": true, "cli": true, "mcp-platform": true, "webhooks": true, "gitops-pair": true}
	deployingGroup := map[string]int{}
	for i, g := range groups {
		for _, label := range g.labels {
			if !deploying[label] {
				continue
			}
			if other, ok := deployingGroup[g.identity]; ok && other != i {
				t.Errorf("identity %s deploys from groups %d and %d side by side; %s is one of them", g.identity, other+1, i+1, label)
			}
			deployingGroup[g.identity] = i
		}
	}
}

// The sample journeys connect the fixture repository through the GitHub installation
// bind_fixture_installation binds, so their group acts as the identity it binds it to.
func TestStagingValidateBindsTheFixtureToTheSampleJourneysIdentity(t *testing.T) {
	script, _ := validateScript(t)
	m := regexp.MustCompile(`(?m)^FIXTURE_IDENTITY=(\S+)$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("infra/validate/validate.sh sets no FIXTURE_IDENTITY")
	}
	groups, _ := journeyGroupFilters(t)
	for _, g := range groups {
		if slices.Contains(g.labels, "j09") && g.identity != m[1] {
			t.Errorf("the sample journeys act as %s, and the fixture's installation is bound to %s", g.identity, m[1])
		}
	}
	bind := regexp.MustCompile(`(?s)bind_fixture_installation\(\) \{.*?\n\}`).FindString(script)
	if !strings.Contains(bind, `identity_dir "$FIXTURE_IDENTITY"`) || strings.Contains(bind, "LOOP_RUNTIME_DOGFOOD_JWT_PATH") {
		t.Errorf("bind_fixture_installation does not read the token of FIXTURE_IDENTITY:\n%s", bind)
	}
}

// run_suite builds the suite once and runs a group per JOURNEY_GROUPS entry through
// journey-groups.sh, each with -ginkgo.fail-on-empty so a group whose filter selects
// nothing fails.
func TestStagingValidateRunsTheJourneyGroupsSideBySide(t *testing.T) {
	script, body := validateScript(t)
	if !strings.Contains(body, "infra/staging/journey-groups.sh") || !strings.Contains(body, `"${JOURNEY_GROUPS[@]}"`) {
		t.Errorf("run_suite does not run JOURNEY_GROUPS through journey-groups.sh:\n%s", body)
	}
	if !regexp.MustCompile(`go test -c -tags=live`).MatchString(body) {
		t.Errorf("run_suite does not build the suite once before the groups:\n%s", body)
	}
	group := regexp.MustCompile(`(?s)run_group\(\) \{.*?\n\}`).FindString(script)
	if group == "" {
		t.Fatal("no run_group in infra/validate/validate.sh")
	}
	for _, want := range []string{"-ginkgo.label-filter=", "-ginkgo.fail-on-empty", "-test.v", "LOOP_RUNTIME_DOGFOOD_JWT_PATH=", "LOOP_RUNTIME_DOGFOOD_SESSION_PATH="} {
		if !strings.Contains(group, want) {
			t.Errorf("run_group runs a group without %s:\n%s", want, group)
		}
	}
}

// A merge waited up to five minutes for the timer before its deploy started. The deploy
// itself exits at once when develop has no new head, so the timer looks every minute.
func TestStagingDeployTimerLooksForANewHeadEveryMinute(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/systemd/loop-runtime-staging-deploy.timer"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^OnUnitInactiveSec=1min$`).Match(data) {
		t.Errorf("loop-runtime-staging-deploy.timer does not look for a new head every minute:\n%s", data)
	}
}

// A round on a platform whose OpenAI key is refused stops before the journeys and says so in
// its status, where it used to fail four journeys with errors that never named the key (#1987).
func TestAStagingRoundStopsOnARejectedOpenAIKey(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	alarm := filepath.Join(dir, "alarm.sh")
	body := "echo \"$*\" >>" + calls + "\necho 'alarm openai-key: opened #1'\n" +
		"echo 'OpenAI key rejected (401): renew data-plane-openai-api-key' >&2\nexit 1\n"
	if err := os.WriteFile(alarm, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, "DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_STATUS_TOKEN_FILE="+token, "VALIDATE_DEV_IMAGES_LEFT_DIR="+t.TempDir(), "VALIDATE_ALARM_SCRIPT="+alarm)

	if run.err == nil {
		t.Fatalf("a round validated a platform whose OpenAI key is refused\n%s", run.out)
	}
	if got, _ := os.ReadFile(calls); strings.TrimSpace(string(got)) != "check-openai-key" {
		t.Errorf("the round ran the alarm script with %q, want check-openai-key once", got)
	}
	if run.groups != "" {
		t.Errorf("journey groups ran with a refused key: %q", run.groups)
	}
	state, description := lastImpactStatus(readStatuses(t, run.dir), "staging/validate")
	if state != "failure" || !strings.Contains(description, "OpenAI key rejected (401)") {
		t.Errorf("staging/validate is %s %q, want failure naming the refused key", state, description)
	}
}
