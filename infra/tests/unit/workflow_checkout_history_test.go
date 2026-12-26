// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// No checkout fetches every branch and tag (#1603). actions/checkout with fetch-depth 0 fetches
// +refs/heads/* and +refs/tags/*, and with hundreds of agent branches that fetch stalled past the
// checkout's timeout. A job that reads history checks out at depth 1 and then runs
// .github/actions/fetch-history, which fetches HEAD's history and the branches the job names.

type historyWorkflow struct {
	Jobs map[string]struct {
		TimeoutMinutes string `yaml:"timeout-minutes"`
		Steps          []struct {
			Uses           string         `yaml:"uses"`
			Run            string         `yaml:"run"`
			TimeoutMinutes string         `yaml:"timeout-minutes"`
			With           map[string]any `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func workflowFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no workflow under .github/workflows: this test checked nothing")
	}
	return files
}

// A git fetch whose refspec names every branch.
var fetchesEveryBranch = regexp.MustCompile(`git\b[^\n]*\bfetch\b[^\n]*refs/heads/\*`)

func TestNoCheckoutFetchesEveryBranch(t *testing.T) {
	historyUses := 0
	for _, file := range workflowFiles(t) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var wf historyWorkflow
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		name := filepath.Base(file)
		for jobName, job := range wf.Jobs {
			checkoutDepth := ""
			for i, step := range job.Steps {
				where := name + " " + jobName + " step " + strconv.Itoa(i)
				if strings.HasPrefix(step.Uses, "actions/checkout@") {
					checkoutDepth = "1"
					if v, ok := step.With["fetch-depth"]; ok {
						checkoutDepth = strings.TrimSpace(toString(v))
					}
					// An expression could resolve to 0, so only a literal depth passes.
					if n, err := strconv.Atoi(checkoutDepth); err != nil || n < 1 {
						t.Errorf("%s: fetch-depth %q; 0 fetches every branch and tag. Check out at a literal depth of 1 or more and use .github/actions/fetch-history for history", where, checkoutDepth)
					}
				}
				if fetchesEveryBranch.MatchString(step.Run) {
					t.Errorf("%s: the step fetches refs/heads/*, every branch", where)
				}
				if strings.HasSuffix(step.Uses, "/.github/actions/fetch-history") || step.Uses == "./.github/actions/fetch-history" {
					historyUses++
					if checkoutDepth != "1" {
						t.Errorf("%s: fetch-history follows a checkout of depth %q, want 1", where, checkoutDepth)
					}
					stepTimeout, _ := strconv.Atoi(step.TimeoutMinutes)
					if stepTimeout < 1 || stepTimeout > 5 {
						t.Errorf("%s: fetch-history has timeout-minutes %q, want 1 to 5", where, step.TimeoutMinutes)
					}
					if jobTimeout, err := strconv.Atoi(job.TimeoutMinutes); err == nil && stepTimeout >= jobTimeout {
						t.Errorf("%s: fetch-history's timeout of %d minutes is not shorter than its job's %d", where, stepTimeout, jobTimeout)
					}
				}
			}
		}
	}
	if historyUses == 0 {
		t.Fatal("no workflow uses .github/actions/fetch-history: the jobs that read history have none")
	}
	if script := fetchHistoryScript(t); fetchesEveryBranch.MatchString(script) || strings.Contains(script, "refs/tags/") {
		t.Error("fetch-history fetches every branch or the tags")
	}
}

// fetchHistoryScript is the run of the composite action's one step.
func fetchHistoryScript(t *testing.T) string {
	t.Helper()
	var action struct {
		Runs struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "actions", "fetch-history", "action.yml")), &action); err != nil {
		t.Fatal(err)
	}
	if len(action.Runs.Steps) != 1 || action.Runs.Steps[0].Run == "" {
		t.Fatalf("fetch-history has %d steps, want one that runs a script", len(action.Runs.Steps))
	}
	return action.Runs.Steps[0].Run
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

// historyFixture is an origin with develop, a pull request branch on it, an unrelated agent
// branch and a tag, and a clone made the way actions/checkout makes one at depth 1.
type historyFixture struct {
	t              *testing.T
	origin, clone  string
	develop, pr    string
	agent          string
	prCommitsTotal int
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=develop"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newHistoryFixture(t *testing.T, filter string) *historyFixture {
	t.Helper()
	f := &historyFixture{t: t, origin: t.TempDir(), clone: t.TempDir()}
	commit := func(msg string) string {
		path := filepath.Join(f.origin, strings.ReplaceAll(msg, " ", "-")+".txt")
		if err := os.WriteFile(path, []byte(msg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, f.origin, "add", ".")
		gitIn(t, f.origin, "commit", "-q", "-m", msg)
		return gitIn(t, f.origin, "rev-parse", "HEAD")
	}
	gitIn(t, f.origin, "init", "-q")
	gitIn(t, f.origin, "config", "uploadpack.allowFilter", "true")
	gitIn(t, f.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	commit("first")
	commit("second")
	gitIn(t, f.origin, "tag", "v1.0.0")
	f.develop = commit("third")
	gitIn(t, f.origin, "switch", "-q", "-c", "agent-elsewhere")
	f.agent = commit("agent work")
	gitIn(t, f.origin, "switch", "-q", "develop")
	gitIn(t, f.origin, "switch", "-q", "-c", "pr")
	commit("pr one")
	f.pr = commit("pr two")
	f.prCommitsTotal = 5
	gitIn(t, f.origin, "switch", "-q", "develop")

	// What actions/checkout runs with fetch-depth 1.
	gitIn(t, f.clone, "init", "-q")
	gitIn(t, f.clone, "remote", "add", "origin", "file://"+f.origin)
	args := []string{"-c", "protocol.version=2", "fetch", "--no-tags", "--prune", "--no-recurse-submodules", "--depth=1"}
	if filter != "" {
		args = append(args, "--filter="+filter)
	}
	gitIn(t, f.clone, append(args, "origin", "+"+f.pr+":refs/remotes/pull/1/merge")...)
	gitIn(t, f.clone, "switch", "-q", "--detach", "refs/remotes/pull/1/merge")
	return f
}

func (f *historyFixture) run(branches, filter string) (string, error) {
	f.t.Helper()
	// As GitHub runs a composite step with shell: bash.
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", fetchHistoryScript(f.t))
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"REPO_PATH="+f.clone, "BRANCHES="+branches, "FILTER="+filter,
		"TOKEN=not-a-real-token", "SERVER_URL=https://github.com")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestFetchHistoryTakesHeadsHistoryAndTheNamedBranchesOnly(t *testing.T) {
	for _, filter := range []string{"", "blob:none"} {
		t.Run("filter="+filter, func(t *testing.T) {
			f := newHistoryFixture(t, filter)
			if out, err := f.run("develop", filter); err != nil {
				t.Fatalf("fetch-history failed: %v\n%s", err, out)
			}
			if got := gitIn(t, f.clone, "rev-parse", "--is-shallow-repository"); got != "false" {
				t.Errorf("the clone is still shallow (%s)", got)
			}
			if got := gitIn(t, f.clone, "rev-list", "--count", "HEAD"); got != strconv.Itoa(f.prCommitsTotal) {
				t.Errorf("HEAD has %s commits of history, want %d", got, f.prCommitsTotal)
			}
			if got := gitIn(t, f.clone, "rev-parse", "refs/remotes/origin/develop"); got != f.develop {
				t.Errorf("origin/develop is %s, want %s", got, f.develop)
			}
			// The base and the head meet, as the diff-scoped gates need.
			if got := gitIn(t, f.clone, "merge-base", "refs/remotes/origin/develop", "HEAD"); got != f.develop {
				t.Errorf("merge base is %s, want %s", got, f.develop)
			}
			if got := gitIn(t, f.clone, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/agent-elsewhere", "refs/tags"); got != "" {
				t.Errorf("refs the job did not name arrived: %s", got)
			}
			check := exec.Command("git", "-C", f.clone, "cat-file", "-e", f.agent+"^{commit}")
			check.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
			if check.Run() == nil {
				t.Error("the other branch's commit arrived")
			}
		})
	}
}

func TestFetchHistoryFailsWhenANamedBranchIsMissing(t *testing.T) {
	f := newHistoryFixture(t, "")
	if out, err := f.run("no-such-branch", ""); err == nil {
		t.Fatalf("fetch-history succeeded without the branch it was asked for:\n%s", out)
	}
}

func TestFetchHistoryRefusesACloneThatIsNotShallow(t *testing.T) {
	f := newHistoryFixture(t, "")
	gitIn(t, f.clone, "fetch", "-q", "--no-tags", "--unshallow", "origin", f.pr)
	out, err := f.run("", "")
	if err == nil || !strings.Contains(out, "is not shallow") {
		t.Fatalf("fetch-history accepted a full clone (err %v):\n%s", err, out)
	}
}

func TestFetchHistoryRefusesAnInvalidBranchName(t *testing.T) {
	f := newHistoryFixture(t, "")
	out, err := f.run("bad..name", "")
	if err == nil || !strings.Contains(out, "not a valid branch name") {
		t.Fatalf("fetch-history accepted an invalid branch name (err %v):\n%s", err, out)
	}
}
