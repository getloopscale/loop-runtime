// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// infra/validate/journey-impact.sh picks the journey groups a change can reach, by the rules
// of infra/validate/journey-impact.json; infra/validate/validate.sh runs only those on staging,
// and every group on a schedule. These tests run the script over a scratch repository, and
// validate.sh with the suite replaced.

type impactRules struct {
	Rules []struct {
		Prefix   string          `json:"prefix"`
		Journeys json.RawMessage `json:"journeys"`
	} `json:"rules"`
}

func readImpactRules(t *testing.T) impactRules {
	t.Helper()
	var rules impactRules
	if err := json.Unmarshal([]byte(readRepoFile(t, "infra", "validate", "journey-impact.json")), &rules); err != nil {
		t.Fatal(err)
	}
	return rules
}

// suiteLabels are the journey labels the dogfood suite declares, by the file that declares them.
func suiteLabels(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/*_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string][]string{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range dogfoodLabels.FindAllStringSubmatch(string(data), -1) {
			labels[m[1]] = append(labels[m[1]], filepath.Base(file))
		}
	}
	return labels
}

// A path no rule matches runs every journey, so a new top-level directory would run them all
// without anyone deciding it: each one has a rule of its own.
func TestEveryTopLevelDirectoryHasAnImpactRule(t *testing.T) {
	out, err := exec.Command("git", "-C", repoRoot(), "ls-tree", "-d", "--name-only", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	var prefixes []string
	for _, rule := range readImpactRules(t).Rules {
		prefixes = append(prefixes, rule.Prefix)
	}
	for _, dir := range strings.Fields(string(out)) {
		if !slices.Contains(prefixes, dir+"/") {
			t.Errorf("no rule of infra/validate/journey-impact.json has the prefix %q", dir+"/")
		}
	}
}

// A rule names journeys that exist, and every group staging runs can be picked without the
// rest: some file of the suite labels one of its journeys, so a change to it runs that group.
func TestEveryJourneyGroupCanBePickedAlone(t *testing.T) {
	labels := suiteLabels(t)
	for _, rule := range readImpactRules(t).Rules {
		var all string
		if json.Unmarshal(rule.Journeys, &all) == nil {
			if all != "all" {
				t.Errorf("rule %q names %q; a rule names \"all\" or a list of journeys", rule.Prefix, all)
			}
			continue
		}
		var journeys []string
		if err := json.Unmarshal(rule.Journeys, &journeys); err != nil {
			t.Fatalf("rule %q: %v", rule.Prefix, err)
		}
		for _, journey := range journeys {
			if _, ok := labels[journey]; !ok && journey != "screens" {
				t.Errorf("rule %q names %q, which no journey of the suite is labelled", rule.Prefix, journey)
			}
		}
	}
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s\n%s", run.err, run.out, run.stagingLog)
	}
	for _, group := range strings.Split(strings.TrimSpace(run.groups), "\n") {
		_, filter, _ := strings.Cut(group, ": ")
		reachable := false
		for _, journey := range strings.Split(filter, " || ") {
			if len(labels[journey]) > 0 {
				reachable = true
			}
		}
		if !reachable {
			t.Errorf("no file of the suite labels a journey of %q, so no change picks it alone", group)
		}
	}
}

// impactRepo is a scratch git repository with one commit, base.
type impactRepo struct {
	t    *testing.T
	dir  string
	base string
}

func newImpactRepo(t *testing.T) *impactRepo {
	t.Helper()
	r := &impactRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write(map[string]string{
		"docs/guide.md": "a guide\n",
		"infra/tests/livetest/dogfood/journey_cli_live_test.go":           "var _ = Describe(\"CLI\", Label(\"live\", \"dogfood\", \"cli\"))\n",
		"infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go": "var _ = Describe(\"App\", Label(\"live\", \"dogfood\", \"app-lifecycle\"))\n",
		"infra/tests/livetest/dogfood/helpers.go":                         "package dogfood\n",
		"infra/staging/screens/screens.spec.mjs":                          "test()\n",
		"api/internal/x.go":                                               "package internal\n",
	})
	r.base = r.commit("base")
	return r
}

func (r *impactRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *impactRepo) write(files map[string]string) {
	r.t.Helper()
	for name, body := range files {
		path := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *impactRepo) commit(message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", message)
	return r.git("rev-parse", "HEAD")
}

// change commits files on top of base and returns the new head.
func (r *impactRepo) change(files map[string]string) string {
	r.t.Helper()
	r.write(files)
	return r.commit("change")
}

var impactGroups = []string{"sample: j06 || j08", "validate: app-lifecycle || j10", "cli: cli"}

// pick runs journey-impact.sh from base to head over impactGroups.
func (r *impactRepo) pick(base, head string) []string {
	r.t.Helper()
	args := append([]string{filepath.Join(repoRoot(), "infra/validate/journey-impact.sh"),
		filepath.Join(repoRoot(), "infra/validate/journey-impact.json"), r.dir, base, head}, impactGroups...)
	out, err := exec.Command("bash", args...).Output()
	if err != nil {
		r.t.Fatalf("journey-impact.sh: %v", err)
	}
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", "\t"))
}

func picked(lines ...string) []string {
	return strings.Fields(strings.Join(lines, "\t"))
}

func TestAChangeToAJourneyFilePicksItsGroupAlone(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"infra/tests/livetest/dogfood/journey_cli_live_test.go": "var _ = Describe(\"CLI\", Label(\"live\", \"dogfood\", \"cli\"))\n// more\n"})
	if got, want := r.pick(r.base, head), picked("cli: cli"); !slices.Equal(got, want) {
		t.Errorf("picked %q, want %q", got, want)
	}
}

func TestAChangeNoJourneyReadsPicksNothing(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"docs/guide.md": "a longer guide\n", "infra/tests/unit/x_test.go": "package unit\n"})
	if got := r.pick(r.base, head); len(got) != 0 {
		t.Errorf("picked %q, want nothing", got)
	}
}

func TestAChangeToTheScreensPicksTheScreensAlone(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"infra/staging/screens/screens.spec.mjs": "test(1)\n"})
	if got, want := r.pick(r.base, head), picked("screens"); !slices.Equal(got, want) {
		t.Errorf("picked %q, want %q", got, want)
	}
}

// Every group and the screens: a product path, a shared file of the suite, a path no rule
// matches, and a base that is not an ancestor of the head.
func TestAChangeThatCanReachEveryJourneyPicksEveryGroup(t *testing.T) {
	every := picked(append(slices.Clone(impactGroups), "screens")...)
	for name, files := range map[string]map[string]string{
		"product code":         {"api/internal/x.go": "package internal\n\nvar X = 1\n"},
		"a shared suite file":  {"infra/tests/livetest/dogfood/helpers.go": "package dogfood\n\nvar Y = 1\n"},
		"a path with no rule":  {"newdir/thing.txt": "new\n"},
		"a deleted suite file": {},
	} {
		t.Run(name, func(t *testing.T) {
			r := newImpactRepo(t)
			if name == "a deleted suite file" {
				r.git("rm", "-q", "infra/tests/livetest/dogfood/journey_cli_live_test.go")
			}
			head := r.change(files)
			if got := r.pick(r.base, head); !slices.Equal(got, every) {
				t.Errorf("picked %q, want %q", got, every)
			}
		})
	}
	t.Run("a base that is not an ancestor", func(t *testing.T) {
		r := newImpactRepo(t)
		r.git("checkout", "-q", "--orphan", "other")
		other := r.commit("unrelated")
		if got := r.pick(other, r.base); !slices.Equal(got, every) {
			t.Errorf("picked %q, want %q", got, every)
		}
	})
}

// impactRound runs staging's validate.sh on head of the scratch repository, with the impact
// state given, and returns the run, the commit statuses it posted and the state directory.
func impactRound(t *testing.T, r *impactRepo, head string, state map[string]string, extraEnv ...string) (validateRun, []map[string]string, string) {
	t.Helper()
	stateDir := t.TempDir()
	for name, body := range state {
		path := filepath.Join(stateDir, "validate", "impact", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append([]string{"DEPLOY_GITHUB_API=" + h.server.URL, "DEPLOY_STATUS_TOKEN_FILE=" + token,
		"VALIDATE_CHECKOUT=" + r.dir, "DEPLOY_STATE_DIR=" + stateDir}, extraEnv...)
	run := runValidate(t, "infra/staging/validate.sh", []string{head}, env...)
	return run, readStatuses(t, run.dir), stateDir
}

// readStatuses are the commit statuses a runValidate run posted, in order.
func readStatuses(t *testing.T, dir string) []map[string]string {
	t.Helper()
	var statuses []map[string]string
	data, _ := os.ReadFile(filepath.Join(dir, "statuses"))
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		status := map[string]string{}
		if err := json.Unmarshal([]byte(line), &status); err != nil {
			t.Fatalf("status %q: %v", line, err)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// lastImpactStatus is the state and description of the last status posted in context.
func lastImpactStatus(statuses []map[string]string, context string) (string, string) {
	state, description := "", ""
	for _, s := range statuses {
		if s["context"] == context {
			state, description = s["state"], s["description"]
		}
	}
	return state, description
}

func readState(t *testing.T, stateDir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "validate", "impact", name))
	if err != nil {
		t.Fatalf("no %s: %v", name, err)
	}
	return strings.TrimSpace(string(data))
}

func TestAStagingRoundRunsTheGroupsTheChangedPathsReach(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"infra/tests/livetest/dogfood/journey_cli_live_test.go": "var _ = Describe(\"CLI\", Label(\"live\", \"dogfood\", \"cli\"))\n// more\n"})
	recent := fmt.Sprintf("%s %d\n", r.base, time.Now().Unix()-60)
	run, statuses, stateDir := impactRound(t, r, head, map[string]string{"last-green": r.base + "\n", "last-full": recent})
	if run.err != nil {
		t.Fatalf("%v\n%s\n%s", run.err, run.out, run.stagingLog)
	}
	if got := strings.TrimSpace(run.groups); got != "cli: cli" {
		t.Errorf("the round ran the groups %q, want only cli: cli", got)
	}
	state, description := lastImpactStatus(statuses, "staging/validate")
	if state != "success" || !strings.Contains(description, "1 of ") || !strings.Contains(description, r.base[:7]) {
		t.Errorf("staging/validate is %s %q; want success naming 1 of the groups and the base %s", state, description, r.base[:7])
	}
	if state, _ := lastImpactStatus(statuses, "staging/validate-full"); state != "" {
		t.Errorf("a round of one group posted staging/validate-full %s", state)
	}
	if got := readState(t, stateDir, "last-green"); got != head {
		t.Errorf("last-green is %q, want the validated %s", got, head)
	}
	if got := readState(t, stateDir, "last-full"); got != strings.TrimSpace(recent) {
		t.Errorf("a round of one group changed last-full to %q", got)
	}
}

func TestAStagingRoundWhoseChangeReachesNoJourneyRunsNone(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"docs/guide.md": "a longer guide\n"})
	run, statuses, _ := impactRound(t, r, head, map[string]string{"last-green": r.base, "last-full": fmt.Sprintf("%s %d", r.base, time.Now().Unix())})
	if run.err != nil {
		t.Fatalf("%v\n%s\n%s", run.err, run.out, run.stagingLog)
	}
	if run.groups != "" {
		t.Errorf("the round ran groups %q for a change no journey reads", run.groups)
	}
	if state, description := lastImpactStatus(statuses, "staging/validate"); state != "success" || !strings.Contains(description, "0 of ") {
		t.Errorf("staging/validate is %s %q; want success naming 0 of the groups", state, description)
	}
}

// Every group runs, and staging/validate-full is posted, when the last full round is too old,
// when none is recorded and when one is asked for.
func TestAStagingRoundRunsEveryGroupWhenAFullRoundIsDue(t *testing.T) {
	everyGroup := strings.TrimSpace(stagingRun(t).groups)
	for name, state := range map[string]map[string]string{
		"the last full round is too old": {"last-full": fmt.Sprintf("%s %d", strings.Repeat("a", 40), time.Now().Unix()-3*3600-1)},
		"no full round is recorded":      {},
		"a full round is asked for":      {"last-full": fmt.Sprintf("%s %d", strings.Repeat("a", 40), time.Now().Unix()), "full-requested": ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newImpactRepo(t)
			head := r.change(map[string]string{"docs/guide.md": "a longer guide\n"})
			state["last-green"] = r.base
			run, statuses, stateDir := impactRound(t, r, head, state)
			if run.err != nil {
				t.Fatalf("%v\n%s\n%s", run.err, run.out, run.stagingLog)
			}
			if got := strings.TrimSpace(run.groups); got != everyGroup {
				t.Errorf("the round ran\n%s\nwant every group\n%s", got, everyGroup)
			}
			if got, _ := lastImpactStatus(statuses, "staging/validate-full"); got != "success" {
				t.Errorf("staging/validate-full is %q, want success", got)
			}
			if got := readState(t, stateDir, "last-full"); !strings.HasPrefix(got, head+" ") {
				t.Errorf("last-full is %q, want the round of %s", got, head)
			}
			if _, err := os.Stat(filepath.Join(stateDir, "validate", "impact", "full-requested")); !os.IsNotExist(err) {
				t.Errorf("the request for a full round is still there after the round: %v", err)
			}
		})
	}
}

// A failed full round posts staging/validate-full failure and records no green round.
func TestAFailedFullRoundPostsItsFailure(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"docs/guide.md": "a longer guide\n"})
	stateDir := t.TempDir()
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := runValidate(t, "infra/staging/validate.sh", []string{head}, "DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_STATUS_TOKEN_FILE="+token, "VALIDATE_CHECKOUT="+r.dir, "DEPLOY_STATE_DIR="+stateDir, "FAIL_SUITE=only")
	if run.err == nil {
		t.Fatalf("a round whose suite failed exited 0\n%s", run.out)
	}
	if state, description := lastImpactStatus(readStatuses(t, run.dir), "staging/validate-full"); state != "failure" {
		t.Errorf("staging/validate-full is %s %q, want failure", state, description)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "validate", "impact", "last-green")); !os.IsNotExist(err) {
		t.Errorf("a failed round recorded a green round: %v", err)
	}
}

// The dev loop swaps an image into staging and records it until its rollback succeeded; a
// round refuses to validate a platform that still runs one.
func TestAStagingRoundRefusesAPlatformThatRunsADevImage(t *testing.T) {
	left := t.TempDir()
	line := "ghcr.io/getloopscale/loopruntime-api:dev-22f6be5 22f6be5 2026-12-29T11:30:00Z"
	if err := os.WriteFile(filepath.Join(left, "api"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, "DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_STATUS_TOKEN_FILE="+token, "VALIDATE_DEV_IMAGES_LEFT_DIR="+left)
	if run.err == nil {
		t.Fatalf("a round validated a platform with a dev image left\n%s", run.out)
	}
	if !strings.Contains(run.out, "dev image left on api: "+line) {
		t.Errorf("the refusal does not name the image left:\n%s", run.out)
	}
	if run.groups != "" {
		t.Errorf("journey groups ran on a dev image: %q", run.groups)
	}
	if state, _ := lastImpactStatus(readStatuses(t, run.dir), "staging/validate"); state != "failure" {
		t.Errorf("staging/validate is %q, want failure", state)
	}
}

// A round of the screen pass alone runs no group, plans no deadline for them, and records
// neither a green nor a full round, even on a fresh state.
func TestAScreensOnlyRoundRunsNoGroupAndRecordsNoRound(t *testing.T) {
	r := newImpactRepo(t)
	head := r.change(map[string]string{"api/internal/x.go": "package internal\n\nvar X = 2\n"})
	run, statuses, stateDir := impactRound(t, r, head, map[string]string{}, "VALIDATE_SCREENS_ONLY=yes")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if run.groups != "" {
		t.Errorf("a screens-only round ran groups %q", run.groups)
	}
	if strings.Contains(run.stagingLog, "the round is given") || strings.Contains(run.stagingLog, "every journey group") {
		t.Errorf("a screens-only round planned the journey groups:\n%s", run.stagingLog)
	}
	if state, _ := lastImpactStatus(statuses, "staging/validate-full"); state != "" {
		t.Errorf("a screens-only round posted staging/validate-full %s", state)
	}
	if state, description := lastImpactStatus(statuses, "staging/validate"); state != "success" || !strings.Contains(description, "screen pass alone") {
		t.Errorf("staging/validate is %s %q; want success saying only the screens ran", state, description)
	}
	for _, name := range []string{"last-green", "last-full"} {
		if _, err := os.Stat(filepath.Join(stateDir, "validate", "impact", name)); !os.IsNotExist(err) {
			t.Errorf("a screens-only round recorded %s: %v", name, err)
		}
	}
}
