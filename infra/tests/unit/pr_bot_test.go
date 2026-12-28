// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The pull requests the pipeline opens itself (preprod's image pins and chart digests) carry the
// token of a GitHub App of their own, whose key lives only in the pr-bot environment. That
// environment takes develop alone, so no other branch or job can mint the token.

// prBotJobs are the jobs that open a pull request with the bot's token.
var prBotJobs = []struct{ workflow, job string }{
	{"release-artifacts.yml", "preprod-pins"},
	{"chart-mirror.yml", "preprod-digests-pr"},
	{"drill-postgres-pin.yml", "pin"},
}

// The environment refuses any branch but develop, so a pr-bot job that can start elsewhere fails
// before its first step. A schedule always runs on the default branch, main: drill-postgres-pin's
// weekly run was rejected so ("Branch main is not allowed to deploy to pr-bot", run 52299939164).
func TestEveryPRBotJobIsCheckedAndRunsOnDevelopOnly(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflow found (%v)", err)
	}
	found := 0
	for _, f := range files {
		workflow := filepath.Base(f)
		for name, job := range ciJobs(t, workflow) {
			if environmentName(job.Environment) != "pr-bot" {
				continue
			}
			found++
			if !slices.Contains(prBotJobs, struct{ workflow, job string }{workflow, name}) {
				t.Errorf("%s %s runs in pr-bot but is not in prBotJobs, so nothing checks it", workflow, name)
			}
			if !strings.Contains(job.If, "github.ref == 'refs/heads/develop'") {
				t.Errorf("%s %s runs in pr-bot without `github.ref == 'refs/heads/develop'` in its if (%q): on any other ref the environment rejects it", workflow, name, job.If)
			}
		}
	}
	if found == 0 {
		t.Fatal("no job runs in pr-bot: this test checks nothing")
	}
}

func environmentName(v any) string {
	switch e := v.(type) {
	case string:
		return e
	case map[string]any:
		return fmt.Sprint(e["name"])
	}
	return ""
}

func TestPRBotJobsMintTheirTokenInThePRBotEnvironment(t *testing.T) {
	for _, j := range prBotJobs {
		job, ok := ciJobs(t, j.workflow)[j.job]
		if !ok {
			t.Errorf("%s has no %s job", j.workflow, j.job)
			continue
		}
		if env := environmentName(job.Environment); env != "pr-bot" {
			t.Errorf("%s %s runs in environment %q, want pr-bot", j.workflow, j.job, env)
		}
		if !strings.Contains(job.If, "refs/heads/develop") {
			t.Errorf("%s %s must run on develop only: if %q", j.workflow, j.job, job.If)
		}
		// The check reads its script from the checkout, so only the checkout comes before it.
		check := slices.IndexFunc(job.Steps, func(s ciStep) bool { return s.ID == "pr-bot" })
		if check < 0 || !strings.Contains(job.Steps[check].Run, "infra/tools/pr-bot-ready.sh") {
			t.Errorf("%s %s must check the bot's credential with pr-bot-ready.sh, in a step with id pr-bot", j.workflow, j.job)
			continue
		}
		for _, step := range job.Steps[:check] {
			if !strings.HasPrefix(step.Uses, "actions/checkout@") {
				t.Errorf("%s %s: step %q runs before the credential check", j.workflow, j.job, step.Name)
			}
		}
		minted := false
		for _, step := range job.Steps[check+1:] {
			if !strings.Contains(step.If, "steps.pr-bot.outputs.ready == 'true'") {
				t.Errorf("%s %s: step %q runs without the bot's credential: if %q", j.workflow, j.job, step.Name, step.If)
			}
			if strings.HasPrefix(step.Uses, "actions/create-github-app-token@") {
				minted = true
				if fmt.Sprint(step.With["client-id"]) != "${{ vars.PR_BOT_APP_CLIENT_ID }}" ||
					fmt.Sprint(step.With["private-key"]) != "${{ secrets.PR_BOT_APP_PRIVATE_KEY }}" {
					t.Errorf("%s %s mints with %v and %v, want the PR bot's App", j.workflow, j.job, step.With["client-id"], step.With["private-key"])
				}
			}
		}
		if !minted {
			t.Errorf("%s %s mints no App token", j.workflow, j.job)
		}
	}
}

// The bot's key is used by the jobs above and nowhere else, and the agents' App never reaches CI.
func TestOnlyThePRBotJobsReadTheBotKey(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflow found (%v)", err)
	}
	for _, f := range files {
		workflow := filepath.Base(f)
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "AGENTS_APP_") {
			t.Errorf("%s uses the agents' App, which CI never uses", workflow)
		}
		for name, job := range ciJobs(t, workflow) {
			for _, step := range job.Steps {
				reads := strings.Contains(fmt.Sprint(step.With), "PR_BOT_APP_PRIVATE_KEY") ||
					strings.Contains(fmt.Sprint(step.Env), "PR_BOT_APP_PRIVATE_KEY")
				if reads && environmentName(job.Environment) != "pr-bot" {
					t.Errorf("%s %s reads the bot's key outside the pr-bot environment", workflow, name)
				}
			}
		}
	}
}

// runPRBotReady runs the credential check as a workflow step would and returns its outputs and
// its summary.
func runPRBotReady(t *testing.T, clientID, keySet string) (outputs, summary, stdout string) {
	t.Helper()
	dir := t.TempDir()
	out, sum := filepath.Join(dir, "output"), filepath.Join(dir, "summary")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "pr-bot-ready.sh"), "the image pins pull request")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_OUTPUT=" + out, "GITHUB_STEP_SUMMARY=" + sum,
		"PR_BOT_APP_CLIENT_ID=" + clientID, "PR_BOT_APP_KEY_SET=" + keySet}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pr-bot-ready.sh: %v\n%s", err, b)
	}
	o, _ := os.ReadFile(out)
	s, _ := os.ReadFile(sum)
	return string(o), string(s), string(b)
}

func TestPRBotStepsAreSkippedWithAWarningWithoutTheCredential(t *testing.T) {
	for _, c := range []struct{ clientID, keySet, missing string }{
		{"", "false", "PR_BOT_APP_CLIENT_ID"},
		{"Iv23example", "false", "PR_BOT_APP_PRIVATE_KEY"},
		{"", "true", "PR_BOT_APP_CLIENT_ID"},
	} {
		outputs, summary, stdout := runPRBotReady(t, c.clientID, c.keySet)
		if !strings.Contains(outputs, "ready=false") {
			t.Errorf("client id %q, key set %s: outputs %q, want ready=false", c.clientID, c.keySet, outputs)
		}
		if !strings.Contains(summary, c.missing) || !strings.Contains(summary, "the image pins pull request") {
			t.Errorf("client id %q, key set %s: the summary %q does not say that %s is missing for the pull request", c.clientID, c.keySet, summary, c.missing)
		}
		if !strings.Contains(stdout, "::warning") {
			t.Errorf("client id %q, key set %s: no warning annotation in %q", c.clientID, c.keySet, stdout)
		}
	}
}

func TestPRBotStepsRunWithTheCredential(t *testing.T) {
	outputs, summary, stdout := runPRBotReady(t, "Iv23example", "true")
	if !strings.Contains(outputs, "ready=true") {
		t.Errorf("outputs %q, want ready=true", outputs)
	}
	if summary != "" || strings.Contains(stdout, "::warning") {
		t.Errorf("a configured bot warns: summary %q, output %q", summary, stdout)
	}
}
