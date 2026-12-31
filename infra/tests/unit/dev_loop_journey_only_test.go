// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fix to a journey or to a script validate.sh runs needs no image, and used to be proven on
// staging only by the official round of a develop commit: PR CI, the merge queue, the deploy and
// the round, 55 to 90 minutes after the fix existed (5c14bdd and e9ecde7, 2026-12-29 and
// 2026-12-30). dev-loop.sh with no component runs the journey from the commit under test, under
// the shared platform lock, with no image swapped.

// journeyOnlyRepo is a repository whose commit under test, on top of the commit staging runs,
// holds an infra/validate/validate.sh that records what it was run with in record.
func journeyOnlyRepo(t *testing.T, record string) devLoopRepo {
	t.Helper()
	r := devLoopRepo{dir: t.TempDir()}
	devLoopGit(t, r.dir, "init", "-q", "-b", "develop")
	devLoopGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", "deployed")
	r.base = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "-c", "dev/test")
	validate := filepath.Join(r.dir, "infra", "validate", "validate.sh")
	if err := os.MkdirAll(filepath.Dir(validate), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("echo \"args=$* journeys=${VALIDATE_JOURNEYS:-none} bind=${VALIDATE_BIND_CMD:-default} api=$DEPLOY_GITHUB_API "+
		"last-green=$(cat \"$DEPLOY_STATE_DIR/validate/impact/last-green\" 2>/dev/null)\" >>%q\n", record)
	if err := os.WriteFile(validate, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	devLoopGit(t, r.dir, "add", "infra/validate/validate.sh")
	devLoopGit(t, r.dir, "commit", "-q", "-m", "journey fix under test")
	r.sha = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "develop")
	return r
}

// runJourneyOnlyRound runs dev-loop.sh with no component over journeyOnlyRepo and returns what
// the commit's validate.sh recorded, the kubectl and helm calls, the round's output and the repo.
func runJourneyOnlyRound(t *testing.T, journey string, extraEnv ...string) (string, string, string, devLoopRepo) {
	t.Helper()
	stubs, calls, state := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir()
	record := filepath.Join(t.TempDir(), "record")
	repo := journeyOnlyRepo(t, record)
	if err := os.WriteFile(filepath.Join(state, "handled"), []byte(repo.base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	githubEnv := writeDevLoopGitHubStubs(t, stubs)
	for name, body := range map[string]string{
		"kubectl": "#!/bin/sh\necho \"kubectl $*\" >>" + calls + "\n",
		"helm":    "#!/bin/sh\necho \"helm $*\" >>" + calls + "\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), repo.sha, journey)
	cmd.Env = append(os.Environ(),
		"PATH="+stubs+":"+os.Getenv("PATH"),
		"DEV_LOOP_LOCK_DIR="+t.TempDir(),
		"DEV_LOOP_LEFT_DIR="+t.TempDir(),
		"DEV_LOOP_KENV=/nonexistent",
		"DEV_LOOP_STUB_PORT=18997",
		"DEV_LOOP_REBUILD_WINDOW_UTC="+time.Now().UTC().Add(12*time.Hour).Format("15:04"),
		githubEnv,
	)
	cmd.Env = append(append(cmd.Env, repo.env(state)...), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a round of %s alone failed: %v\n%s", journey, err, out)
	}
	ran, _ := os.ReadFile(record)
	log, _ := os.ReadFile(calls)
	return string(ran), string(log), string(out), repo
}

func TestADevRoundOfAJourneyAloneRunsItWithNoImageSwapped(t *testing.T) {
	ranText, logText, outText, repo := runJourneyOnlyRound(t, "app-lifecycle", "DEV_LOOP_JOURNEY_SECONDS=120")
	ran, log, out := []byte(ranText), []byte(logText), []byte(outText)
	if !strings.Contains(string(ran), "args=staging "+repo.sha) || !strings.Contains(string(ran), "journeys=app-lifecycle") {
		t.Errorf("the journey did not run from the commit under test:\n%s\nround output:\n%s", ran, out)
	}
	if !strings.Contains(string(ran), "api=http://127.0.0.1:18997") {
		t.Errorf("the journey's statuses were not sent to the round's stub:\n%s", ran)
	}
	for _, changed := range []string{"set image", "set env", "rollout", "helm "} {
		if strings.Contains(string(log), changed) {
			t.Errorf("a round of a journey alone ran %q:\n%s", changed, log)
		}
	}
	if !strings.Contains(string(out), "components: none") {
		t.Errorf("the round does not say it swaps nothing:\n%s", out)
	}
}

// A journey in no measured table takes its ceiling from the time its journey group is recorded
// to take on staging, plus the 20% journey-groups.sh allows before it warns, so a round of any
// journey of the official validate needs no DEV_LOOP_JOURNEY_SECONDS.
func TestADevRoundTakesItsCeilingFromItsJourneyGroupsRecordedTime(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "validate", "environments", "staging-journey-durations.json"))
	if err != nil {
		t.Fatal(err)
	}
	var durations struct {
		Groups map[string]struct{ Seconds int } `json:"groups"`
	}
	if err := json.Unmarshal(data, &durations); err != nil {
		t.Fatal(err)
	}
	recorded := durations.Groups["validate: app-lifecycle || j10 || j11 || j14"].Seconds
	if recorded == 0 {
		t.Fatal("the durations file records no time for the group of app-lifecycle")
	}
	want := fmt.Sprintf("ceiling %ds", int(math.Ceil(float64(recorded)*1.2)))
	code, out := devLoopDryRun(t, nil, "app-lifecycle", "tenant-operator")
	if code == 2 || !strings.Contains(out, want) {
		t.Errorf("a round of app-lifecycle exited %d:\n%s\nwant a %s from its group's recorded time", code, out, want)
	}
}

// A batch is proven by the declared groups its paths reach, each as its own identity and side by
// side as in the official round: the round named "impact" passes no journey filter, lets
// validate.sh pick the groups from the paths changed since the commit staging runs, and binds the
// fixture's installation as the official round does.
func TestADevRoundByImpactLetsValidatePickTheGroupsSinceTheCommitStagingRuns(t *testing.T) {
	ran, _, out, repo := runJourneyOnlyRound(t, "impact")
	for _, want := range []string{"journeys=none", "bind=default", "last-green=" + repo.base} {
		if !strings.Contains(ran, want) {
			t.Errorf("the impact round's validate.sh ran without %q:\n%s\nround output:\n%s", want, ran, out)
		}
	}
}

// The diagnostic rerun of a red round's journeys binds the fixture's installation to the round's
// identity, as the official round does, so the sample journeys can push and deploy.
func TestADevRoundOfAJourneyBindsTheFixtureWhenAsked(t *testing.T) {
	ran, _, out, _ := runJourneyOnlyRound(t, "j06", "DEV_LOOP_JOURNEY_SECONDS=120", "DEV_LOOP_BIND_FIXTURE=yes")
	if !strings.Contains(ran, "bind=default") || !strings.Contains(ran, "journeys=j06") {
		t.Errorf("the round did not bind the fixture for j06:\n%s\nround output:\n%s", ran, out)
	}
}
