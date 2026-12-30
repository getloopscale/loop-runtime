// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// infra/staging/screens/pillars.json lists the console's pillars, the validate journeys
// that exercise each one and the screens the screen pass opens (#414).

type stagingPillar struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Journeys []string
	Screens  []struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Action struct {
			Does  string           `json:"does"`
			Steps []map[string]any `json:"steps"`
		} `json:"action"`
		Stubs []string `json:"stubs"`
	} `json:"screens"`
}

type stagingPillars struct {
	Project     string          `json:"project"`
	JourneyGaps []string        `json:"journeyGaps"`
	Pillars     []stagingPillar `json:"pillars"`
}

func readStagingPillars(t *testing.T) stagingPillars {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/pillars.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p stagingPillars
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("pillars.json: %v", err)
	}
	if len(p.Pillars) == 0 {
		t.Fatal("pillars.json lists no pillar")
	}
	return p
}

// validateJourneys is the default label filter of infra/validate/validate.sh, split on ||.
func validateJourneys(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(string(data))
	if m == nil {
		t.Fatal("validate.sh has no JOURNEYS default")
	}
	var labels []string
	for _, l := range strings.Split(m[1], "||") {
		labels = append(labels, strings.TrimSpace(l))
	}
	return labels
}

// A pillar is covered when every journey it names runs in the validate. The known gaps
// can only shrink: a pillar that gained its journeys must leave journeyGaps, and a pillar
// without them must be listed there, so a pillar never loses its journey unnoticed.
func TestEveryConsolePillarHasItsJourneysInTheValidateOrIsAKnownGap(t *testing.T) {
	p := readStagingPillars(t)
	journeys := validateJourneys(t)
	ids := map[string]bool{}
	for _, pillar := range p.Pillars {
		ids[pillar.ID] = true
		if len(pillar.Journeys) == 0 {
			t.Errorf("pillar %s names no journey", pillar.ID)
			continue
		}
		var missing []string
		for _, j := range pillar.Journeys {
			if !slices.Contains(journeys, j) {
				missing = append(missing, j)
			}
		}
		gap := slices.Contains(p.JourneyGaps, pillar.ID)
		switch {
		case len(missing) > 0 && !gap:
			t.Errorf("pillar %s: journeys %v are not in the validate's JOURNEYS", pillar.ID, missing)
		case len(missing) == 0 && gap:
			t.Errorf("pillar %s has all its journeys in the validate; remove it from journeyGaps", pillar.ID)
		}
	}
	for _, g := range p.JourneyGaps {
		if !ids[g] {
			t.Errorf("journeyGaps names %s, which is not a pillar", g)
		}
	}
}

// The screens each pillar must have in the pass, by name: the "Telas" column of section 3
// of the plan behind #414 ("a pass that opens every screen listed and runs the main action
// of each one"). The CLI has no screen. A pillar may list more screens than these.
var requiredScreens = map[string][]string{
	"overview":       {"Overview"},
	"projects":       {"Project overview", "Deployments", "Environments", "Repository", "Health", "Logs", "Scaling", "Secrets", "Domains", "Production checklist"},
	"sandboxes":      {"Sandboxes", "Sandbox detail"},
	"artifacts":      {"Artifacts", "Artifact detail", "Share"},
	"memory":         {"Overview", "Memories", "Episodes", "Playground", "Entities", "Graph", "Skills", "Exports", "Webhooks"},
	"knowledge-base": {"Home", "Ask", "Spaces", "Space", "Find in a space", "Map of links", "Sources", "Insights"},
	"prompts":        {"Overview", "Catalog", "New revision"},
	"skills":         {"Overview", "Catalog", "Discovery", "New skill", "Distribution"},
	"trust":          {"Overview", "Violations", "Guardrails", "Enforcement"},
	"observability":  {"Traces", "Sessions", "Experiments"},
	"databases":      {"Databases", "Network", "Restore"},
	"workspace":      {"Workspace"},
	"team":           {"Team", "Members"},
	"billing":        {"Billing"},
	"api-tokens":     {"API Tokens"},
	"audit-log":      {"Audit log"},
	"settings":       {"General", "Webhooks", "Connected apps"},
	"profile":        {"Account"},
	"login":          {"Login", "Registration", "Recovery"},
	"mcp":            {"Consent"},
	"cli":            {},
}

// Every pillar of section 3 has its screens in the pass, and every screen declares the
// main action the pass runs on it. The shape of each action is checked by actions.test.mjs.
func TestEveryConsolePillarHasItsScreensWithAnActionInTheScreenPass(t *testing.T) {
	p := readStagingPillars(t)
	seen := map[string]string{}
	listed := map[string]bool{}
	for _, pillar := range p.Pillars {
		listed[pillar.ID] = true
		required, known := requiredScreens[pillar.ID]
		if !known {
			t.Errorf("pillar %s is not in section 3 of the plan; add it to requiredScreens", pillar.ID)
		}
		names := map[string]bool{}
		for _, s := range pillar.Screens {
			names[s.Name] = true
			switch {
			case s.Path == "" && len(s.Action.Steps) > 0 && s.Action.Steps[0]["goto"] != nil:
				// The screen is reached by the action's first step, as the MCP consent
				// screen is, through the authorization request of a client.
			case !strings.HasPrefix(s.Path, "/"):
				t.Errorf("pillar %s, screen %s: path %q is not absolute", pillar.ID, s.Name, s.Path)
			}
			if other, dup := seen[pillar.ID+s.Name]; dup {
				t.Errorf("pillar %s lists the screen %s twice (%s)", pillar.ID, s.Name, other)
			}
			seen[pillar.ID+s.Name] = s.Path
			if strings.TrimSpace(s.Action.Does) == "" || len(s.Action.Steps) == 0 {
				t.Errorf("pillar %s, screen %s declares no main action", pillar.ID, s.Name)
			}
		}
		for _, name := range required {
			if !names[name] {
				t.Errorf("pillar %s has no screen %q in the pass", pillar.ID, name)
			}
		}
	}
	for id := range requiredScreens {
		if !listed[id] {
			t.Errorf("pillar %s of section 3 is not in pillars.json", id)
		}
	}
	if p.Project == "" {
		t.Error("pillars.json names no project for the {project} screens")
	}
}

// The interpreter of the actions, and the shape of every action pillars.json declares,
// are tested in actions.test.mjs.
func TestTheScreenPassActionsAreSound(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not on PATH; it is a prerequisite for the screen pass tests")
	}
	out, err := exec.Command(node, "--test", filepath.Join(repoRoot(), "infra", "staging", "screens", "actions.test.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("actions.test.mjs failed: %v\n%s", err, out)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/screens.spec.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "runAction(") {
		t.Error("screens.spec.mjs does not run the screens' actions")
	}
}

// The pass runs in the Playwright image of the same version as the package it installs,
// so the browsers in the image are the ones the package expects.
func TestTheScreenPassRunsThePlaywrightImageOfItsPackage(t *testing.T) {
	pkg, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(pkg, &manifest); err != nil {
		t.Fatal(err)
	}
	version := manifest.DevDependencies["@playwright/test"]
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(version) {
		t.Fatalf("@playwright/test is %q, want an exact version", version)
	}
	script, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "mcr.microsoft.com/playwright:v" + version + "-noble"; !strings.Contains(string(script), want) {
		t.Errorf("validate.sh does not run the screen pass in %s", want)
	}
	if _, err := os.Stat(filepath.Join(repoRoot(), "infra/staging/screens/package-lock.json")); err != nil {
		t.Errorf("the screen pass has no package-lock.json, so npm ci cannot pin its dependencies: %v", err)
	}
}

func TestStagingValidateReportsTheScreenPassOnItsOwnStatus(t *testing.T) {
	h := newValidateHarness(t)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}

	got := strings.Join(h.github.contexts(), ",")
	for _, want := range []string{"staging/screens=pending", "staging/screens=success", "staging/validate=success"} {
		if !strings.Contains(got, want) {
			t.Errorf("statuses %s, want %s among them", got, want)
		}
	}
}

// A failed screen pass reports staging/screens failure and leaves staging/validate to the
// journeys: the two statuses answer different questions.
func TestStagingValidateReportsAFailedScreenPassWithoutFailingTheJourneys(t *testing.T) {
	h := newValidateHarness(t)
	h.screensExit = "1"

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed on a failed screen pass: %v\n%s", err, out)
	}
	got := strings.Join(h.github.contexts(), ",")
	for _, want := range []string{"staging/screens=failure", "staging/validate=success"} {
		if !strings.Contains(got, want) {
			t.Errorf("statuses %s, want %s among them", got, want)
		}
	}
}

func TestStagingValidateRunsTheScreenPassWhenAJourneyFails(t *testing.T) {
	h := newValidateHarness(t)
	h.suiteExit = "1"

	if _, err := h.validate(validatedSHA); err == nil {
		t.Fatal("validate passed with a failed journey")
	}
	got := strings.Join(h.github.contexts(), ",")
	for _, want := range []string{"staging/screens=success", "staging/validate=failure"} {
		if !strings.Contains(got, want) {
			t.Errorf("statuses %s, want %s among them", got, want)
		}
	}
}

// The screen pass acts as an identity of its own, with a team no journey group changes: the
// groups of the validation identity change the team's one database and its members, which the
// Databases and Members screens create and remove too.
func TestStagingValidateGivesTheScreenPassASessionOfItsOwn(t *testing.T) {
	h := newValidateHarness(t)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	if log := h.log(); !strings.Contains(log, "screens session="+filepath.Join(h.state, "validate/identities/screens/session")) {
		t.Errorf("the screen pass did not get the session of its own identity; log:\n%s", log)
	}
}

// No journey group acts as the screen pass's identity, so nothing the journeys do changes the
// team whose screens the pass opens, and the pass waits for no group.
func TestNoJourneyGroupActsAsTheScreenPassIdentity(t *testing.T) {
	script, _ := validateScript(t)
	m := regexp.MustCompile(`(?m)^SCREENS_IDENTITY=(\S+)$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("validate.sh sets no SCREENS_IDENTITY")
	}
	if m[1] == "validate" {
		t.Errorf("the screen pass acts as the validation identity, whose groups change the screens' team")
	}
	groups, _ := journeyGroupFilters(t)
	for _, g := range groups {
		if g.identity == m[1] {
			t.Errorf("the journey group of %v acts as the screen pass's identity %s", g.labels, m[1])
		}
	}
}

// The screen pass starts with the journeys and runs beside them, instead of waiting for any
// of them to end.
func TestStagingValidateRunsTheScreenPassBesideTheJourneysFromTheStart(t *testing.T) {
	h := newValidateHarness(t)
	marks := t.TempDir()
	h.suiteBody = fmt.Sprintf(`for _ in $(seq 100); do
  if [ -e %[1]q/screens ]; then echo "the screen pass ran while the journeys ran"; exit 0; fi
  sleep 0.1
done
echo "the screen pass did not start while the journeys ran"
`, marks)
	h.screensBody = fmt.Sprintf("touch %q/screens\n", marks)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	if log := h.log(); !strings.Contains(log, "the screen pass ran while the journeys ran") {
		t.Errorf("the screen pass waited for the journeys; log:\n%s", log)
	}
}

// The journeys and the screen pass run side by side, so each keeps its output in one piece
// in the log: the screen pass's lines come after the journeys', not between them.
func TestStagingValidateKeepsTheScreenPassOutputTogether(t *testing.T) {
	h := newValidateHarness(t)
	h.suiteBody = "for i in 1 2 3 4 5; do echo journey line $i; sleep 0.1; done\n"
	h.screensBody = "for i in 1 2 3 4 5; do echo screen line $i; sleep 0.1; done\n"

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	log := h.log()
	last := strings.LastIndex(log, "journey line")
	first := strings.Index(log, "screen line")
	if last < 0 || first < 0 || first < last {
		t.Errorf("the screen pass's lines are mixed with the journeys'; log:\n%s", log)
	}
}

// A screen may get a 4xx the console treats as a state, such as 404 NOT_CONNECTED for a
// project with no repository. The browser logs it as a console error all the same, so the
// pass accepts it only when pillars.json lists it with the reason, and the spec reads that
// list.
func TestTheScreenPassAcceptsOnlyListedExpectedResponses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/pillars.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		ExpectedResponses []struct {
			Path   string `json:"path"`
			Status int    `json:"status"`
			Why    string `json:"why"`
		} `json:"expectedResponses"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	connect := false
	for _, e := range p.ExpectedResponses {
		if !strings.HasPrefix(e.Path, "/") || e.Status < 400 || e.Status > 499 || strings.TrimSpace(e.Why) == "" {
			t.Errorf("expected response %+v needs an absolute path, a 4xx status and a reason", e)
		}
		if e.Path == "/engine/api/v1/projects/{project}/connect" && e.Status == 404 {
			connect = true
		}
	}
	if !connect {
		t.Error("pillars.json does not list the 404 NOT_CONNECTED of the repository connection")
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/screens.spec.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "expectedResponses") {
		t.Error("screens.spec.mjs does not read expectedResponses")
	}
}

// The API caps an identity at 1,000 reads a minute (#416: the per-address limiter counts only
// calls with no credential), and the pass has an identity of its own. Its workers share two
// thirds of that budget: each paces its /engine calls to the pass's budget over the number of
// workers, the same SCREENS_WORKERS the Playwright config runs, which staging sets.
func TestTheScreenPassPacesItsCallsWithinTheIdentityBudget(t *testing.T) {
	config, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/playwright.config.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*workers: Number\(process\.env\.SCREENS_WORKERS \|\| 1\),`).Match(config) {
		t.Error("playwright.config.mjs does not run the SCREENS_WORKERS workers")
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens/screens.spec.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`engineCallsPerMinute / workers`).Match(spec) || !regexp.MustCompile(`Number\(process\.env\.SCREENS_WORKERS \|\| 1\)`).Match(spec) {
		t.Error("screens.spec.mjs does not split the pass's budget between its workers")
	}
	m := regexp.MustCompile(`SCREENS_ENGINE_CALLS_PER_MINUTE \|\| (\d+)`).FindSubmatch(spec)
	if m == nil {
		t.Fatal("screens.spec.mjs has no SCREENS_ENGINE_CALLS_PER_MINUTE budget")
	}
	main, err := os.ReadFile(filepath.Join(repoRoot(), "api/cmd/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	limit := regexp.MustCompile(`NewIdentityRateLimiter\(ratelimit\.IdentityRateLimitConfig\{\s*Read:\s*ratelimit\.Budget\{Limit:\s*(\d+)`).FindSubmatch(main)
	if limit == nil {
		t.Fatal("api/cmd/main.go: the per-identity read budget was not found")
	}
	var budget, reads int
	fmt.Sscan(string(m[1]), &budget)
	fmt.Sscan(string(limit[1]), &reads)
	if budget <= 0 || budget > reads*2/3 {
		t.Errorf("the pass budget is %d calls a minute; keep it at most two thirds of the identity's %d reads", budget, reads)
	}
}

// Staging runs the screen pass in three browsers, as the identity of its own, and hands both to
// the pass's container.
func TestStagingRunsTheScreenPassInThreeBrowsersAsItsOwnIdentity(t *testing.T) {
	run, calls := zoneHostRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, want := range []string{"-e SCREENS_WORKERS=3 ", "-e SCREENS_IDENTITY_EMAIL=staging-validate-screens@getloopscale.com "} {
		if !strings.Contains(calls, want) {
			t.Errorf("the pass's container was not given %q:\n%s", want, calls)
		}
	}
}

// The screen pass opens the {project} screens in a project of its own, with the probe app
// deployed: it read the journeys' staging-validate before, which app-lifecycle deletes (#426,
// #1038). The project lives as long as the whole pass: Playwright restarts its worker after a
// failed screen and runs beforeAll and afterAll again there, so a setup in those hooks was
// redone after each failure and its second run stopped every later screen (#1058). The global
// setup runs once, and the teardown it returns runs once at the end. The behaviour is in
// project.test.mjs; Node is a prerequisite, as for the edge Worker tests, so its absence fails.
func TestTheScreenPassSetsUpAndRemovesItsOwnProjectOncePerPass(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not on PATH; it is a prerequisite for the screen pass tests")
	}
	out, err := exec.Command(node, "--test", filepath.Join(repoRoot(), "infra", "staging", "screens", "project.test.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("project.test.mjs failed: %v\n%s", err, out)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/screens", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	m := regexp.MustCompile(`globalSetup:\s*'\./([\w-]+\.mjs)'`).FindStringSubmatch(read("playwright.config.mjs"))
	if m == nil {
		t.Fatal("playwright.config.mjs names no globalSetup: the pass's project would be set up again in every worker")
	}
	setup := read(m[1])
	if !regexp.MustCompile(`(?s)export default async function.*?setUpProject\(.*?return async \(\) =>.*?tearDownProject\(`).MatchString(setup) {
		t.Errorf("%s does not set up the project and return the teardown that deletes it", m[1])
	}
	if spec := read("screens.spec.mjs"); strings.Contains(spec, "setUpProject(") || strings.Contains(spec, "tearDownProject(") {
		t.Error("screens.spec.mjs sets up or deletes the project itself, which Playwright repeats in every worker it starts")
	}
}

// A loopback stub is a server the screen opens on its port (screens.spec.mjs), and the pass
// runs its pillars side by side: two screens on one port fail the later one with EADDRINUSE,
// as MCP / Consent did beside Settings / Connected apps on 127.0.0.1:47613.
func TestEveryLoopbackStubOfTheScreenPassHasAPortOfItsOwn(t *testing.T) {
	loopback := regexp.MustCompile(`^http://127\.0\.0\.1:(\d+)/`)
	owner := map[string]string{}
	for _, pillar := range readStagingPillars(t).Pillars {
		for _, screen := range pillar.Screens {
			for _, stub := range screen.Stubs {
				m := loopback.FindStringSubmatch(stub)
				if m == nil {
					continue
				}
				name := pillar.Label + " / " + screen.Name
				if other, taken := owner[m[1]]; taken && other != name {
					t.Errorf("screens %q and %q both serve a stub on 127.0.0.1:%s; give each its own port", other, name, m[1])
				}
				owner[m[1]] = name
			}
		}
	}
	if len(owner) == 0 {
		t.Fatal("no screen serves a loopback stub; the check reads pillars.json wrong")
	}
}
