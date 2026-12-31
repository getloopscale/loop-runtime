package unit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// .github/scripts/formal_group_inputs.py keys a job of formal.yml on what its checks read, and
// a pull request may reuse the result of an earlier run with the same key. These tests hold
// the key to the modules TLC reads, the reuse to a passing run of this repository, and the
// record to the files fanotify saw the checks open.

const formalInputsScript = "formal/sources/check.sh"

// A small formal tree: group "sources" checks a.cfg against Root, which EXTENDS Mid and a
// standard module; Mid INSTANCEs Leaf. Group "other" checks b.cfg against Other. Commented
// and AlsoCommented are named only inside comments of Root.
var formalInputsBase = map[string]string{
	"formal/sources/check.sh": "#!/usr/bin/env bash\n" +
		"[ \"${FORMAL_LIST_CHECKS:-}\" = true ] || exit 3\n" +
		"echo 'sources a Root'\necho 'other b Other'\n",
	"formal/tools/tla2tools.jar":       "jar v1\n",
	"formal/sources/Root.tla":          "---- MODULE Root ----\nEXTENDS Naturals, Mid\n(* EXTENDS Commented *)\n\\* INSTANCE AlsoCommented\nCONSTANTS N\n====\n",
	"formal/sources/Mid.tla":           "---- MODULE Mid ----\nL == INSTANCE Leaf WITH x <- 1\n====\n",
	"formal/sources/Leaf.tla":          "---- MODULE Leaf ----\nCONSTANT x\n====\n",
	"formal/sources/Commented.tla":     "---- MODULE Commented ----\n====\n",
	"formal/sources/AlsoCommented.tla": "---- MODULE AlsoCommented ----\n====\n",
	"formal/sources/Other.tla":         "---- MODULE Other ----\n====\n",
	"formal/sources/a.cfg":             "CONSTANT N = 1\n",
	"formal/sources/b.cfg":             "CONSTANT N = 2\n",
	".github/workflows/formal.yml": "name: Formal models\non:\n  workflow_call: {}\njobs:\n  group:\n" +
		"    # Checks the group.\n    runs-on: ubuntu-latest\n  quick:\n    runs-on: ubuntu-latest\n",
	".github/workflows/ci.yml":               "name: CI\non: push\njobs:\n  formal-models:\n    uses: ./.github/workflows/formal.yml\n",
	".github/scripts/formal_group_inputs.py": "copy\n",
	".github/scripts/ci_job_inputs.py":       "copy\n",
	"README.md":                              "readme\n",
}

type formalInputsCase struct {
	name    string
	change  map[string]string // path -> content; "" removes the file
	env     map[string]string
	changed bool
}

var formalInputsCases = []formalInputsCase{
	{name: "nothing", changed: false},
	{name: "the module of the check", change: map[string]string{"formal/sources/Root.tla": formalInputsBase["formal/sources/Root.tla"] + "\n"}, changed: true},
	{name: "a module it EXTENDS", change: map[string]string{"formal/sources/Mid.tla": "---- MODULE Mid ----\nL == INSTANCE Leaf WITH x <- 2\n====\n"}, changed: true},
	{name: "a module an EXTENDS of it INSTANCEs", change: map[string]string{"formal/sources/Leaf.tla": "---- MODULE Leaf ----\nCONSTANT x\nY == x\n====\n"}, changed: true},
	{name: "a file next to it named as a standard module it EXTENDS", change: map[string]string{"formal/sources/Naturals.tla": "---- MODULE Naturals ----\n====\n"}, changed: true},
	{name: "the configuration of the check", change: map[string]string{"formal/sources/a.cfg": "CONSTANT N = 3\n"}, changed: true},
	{name: "the jar", change: map[string]string{"formal/tools/tla2tools.jar": "jar v2\n"}, changed: true},
	{name: "the script", change: map[string]string{"formal/sources/check.sh": formalInputsBase["formal/sources/check.sh"] + "# more\n"}, changed: true},
	{name: "the group job", change: map[string]string{".github/workflows/formal.yml": strings.Replace(formalInputsBase[".github/workflows/formal.yml"], "    runs-on: ubuntu-latest\n  quick:", "    runs-on: ubuntu-24.04\n  quick:", 1)}, changed: true},
	{name: "the job of ci.yml that calls it", change: map[string]string{".github/workflows/ci.yml": formalInputsBase[".github/workflows/ci.yml"] + "    permissions: {}\n"}, changed: true},
	{name: "the runner image", env: map[string]string{"ImageVersion": "20270101.1"}, changed: true},
	{name: "the Java build", env: map[string]string{"FAKE_JAVA": "openjdk version \"21.0.14\""}, changed: true},
	{name: "a comment of the group job", change: map[string]string{".github/workflows/formal.yml": strings.Replace(formalInputsBase[".github/workflows/formal.yml"], "# Checks the group.", "# Checks one group.", 1)}, changed: false},
	{name: "a module named only in a block comment", change: map[string]string{"formal/sources/Commented.tla": "---- MODULE Commented ----\nX == 1\n====\n"}, changed: false},
	{name: "a module named only in a line comment", change: map[string]string{"formal/sources/AlsoCommented.tla": "---- MODULE AlsoCommented ----\nX == 1\n====\n"}, changed: false},
	{name: "the module of another group", change: map[string]string{"formal/sources/Other.tla": "---- MODULE Other ----\nX == 1\n====\n"}, changed: false},
	{name: "the configuration of another group", change: map[string]string{"formal/sources/b.cfg": "CONSTANT N = 4\n"}, changed: false},
	{name: "a file no check reads", change: map[string]string{"README.md": "changed\n"}, changed: false},
	// Python lists the directory of the scripts when it imports ci_job_inputs, so the names in
	// it are read like a file (run 52640504773).
	{name: "a new file next to the scripts", change: map[string]string{".github/scripts/other.py": "other\n"}, changed: true},
}

// formalInputsTools copies formal_group_inputs.py, with one replacement applied (a mutant) or
// none, and ci_job_inputs.py next to it, and puts a fake java on PATH that prints $FAKE_JAVA.
func formalInputsTools(t *testing.T, old, replacement string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"formal_group_inputs.py", "ci_job_inputs.py"} {
		body, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if name == "formal_group_inputs.py" && old != "" {
			if strings.Count(text, old) != 1 {
				t.Fatalf("mutant target %q appears %d times, want once: update the mutant", old, strings.Count(text, old))
			}
			text = strings.Replace(text, old, replacement, 1)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil { //nolint:gosec // G306: a script
			t.Fatal(err)
		}
	}
	java := "#!/bin/sh\necho \"${FAKE_JAVA:-openjdk version \"21.0.13.1\"}\" >&2\n"
	if err := os.WriteFile(filepath.Join(dir, "java"), []byte(java), 0o755); err != nil { //nolint:gosec // G306: a script
		t.Fatal(err)
	}
	return dir
}

func formalInputsRepo(t *testing.T, change map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	reuseGit(t, dir, "init", "-q", "-b", "main")
	writeTree(t, dir, withFiles(formalInputsBase, change))
	reuseGit(t, dir, "add", "-A")
	reuseGit(t, dir, "commit", "-q", "-m", "tree")
	return dir
}

// formalFind runs `find` and returns its outputs (key=, prior=, reused=) and its log.
func formalFind(t *testing.T, tools, repo, apply string, env map[string]string) (map[string]string, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "inputs.json")
	cmd := exec.Command("python3", filepath.Join(tools, "formal_group_inputs.py"), "find", "--script", formalInputsScript,
		"--groups", "sources", "--root", repo, "--out", out, "--apply", apply)
	cmd.Env = []string{"PATH=" + tools + ":" + os.Getenv("PATH"), "ImageOS=ubuntu26", "ImageVersion=20261214.36.1", "RUNNER_ARCH=X64"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("find: %v\n%s", err, stderr.String())
	}
	outputs := map[string]string{"inputs": out}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		k, v, _ := strings.Cut(line, "=")
		outputs[k] = v
	}
	return outputs, stderr.String()
}

// formalKeyCases returns the cases whose key change disagrees with what they expect.
func formalKeyCases(t *testing.T, tools string) []string {
	t.Helper()
	base, _ := formalFind(t, tools, formalInputsRepo(t, nil), "false", nil)
	var wrong []string
	for _, c := range formalInputsCases {
		got, _ := formalFind(t, tools, formalInputsRepo(t, c.change), "false", c.env)
		if (got["key"] != base["key"]) != c.changed {
			wrong = append(wrong, c.name)
		}
	}
	return wrong
}

func TestTheKeyOfAFormalGroupCoversWhatItsChecksRead(t *testing.T) {
	for _, name := range formalKeyCases(t, formalInputsTools(t, "", "")) {
		var want bool
		for _, c := range formalInputsCases {
			if c.name == name {
				want = c.changed
			}
		}
		t.Errorf("a change to %s: key changed = %v, want %v", name, !want, want)
	}
}

// Each mutant of the dependency closure must change the answer of at least one case.
func TestTheFormalKeyClosureMutantsAreCaught(t *testing.T) {
	mutants := []struct{ name, old, replacement string }{
		{"INSTANCE not followed", "    names += _INSTANCE.findall(text)\n", ""},
		{"EXTENDS not followed", "        names += re.findall(r\"[A-Za-z_][A-Za-z0-9_]*\", match.group(1))\n", "        pass\n"},
		{"only the modules the check names itself", "            pending += module_names(text)\n",
			"            pending += module_names(text) if name == root_module else []\n"},
		{"comments read as TLA+", "    text = strip_comments(text)\n", ""},
		{"the directory of the scripts left out", `, ".github/scripts"]`, `]`},
		{"the configuration left out", "            keys.add(f\"p:{directory}/{config}.cfg\")\n", "            pass\n"},
		{"the runtime left out", `    body["key"] = digest({"format": FORMAT, "script": args.script, "runtime": body["runtime"],`,
			`    body["key"] = digest({"format": FORMAT, "script": args.script,`},
	}
	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {
			if wrong := formalKeyCases(t, formalInputsTools(t, m.old, m.replacement)); len(wrong) == 0 {
				t.Errorf("mutant %q survived: every key case still passes", m.name)
			}
		})
	}
}

// formalArtifactsAPI serves the endpoints `find` reads: the artifacts of a name, a run, and its
// jobs.
type formalArtifactsAPI struct {
	mu        sync.Mutex
	artifacts []map[string]any
	runs      map[string]map[string]any
	jobs      map[string][]map[string]any
	broken    bool
}

func (g *formalArtifactsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.broken {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	path := strings.TrimPrefix(r.URL.Path, "/repos/getloopscale/loop-runtime/")
	switch {
	case path == "actions/artifacts":
		var named []map[string]any
		for _, a := range g.artifacts {
			if a["name"] == r.URL.Query().Get("name") {
				named = append(named, a)
			}
		}
		write(map[string]any{"artifacts": named})
	case strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/jobs"):
		write(map[string]any{"jobs": g.jobs[strings.TrimSuffix(strings.TrimPrefix(path, "actions/runs/"), "/jobs")]})
	case strings.HasPrefix(path, "actions/runs/"):
		run, ok := g.runs[strings.TrimPrefix(path, "actions/runs/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(run)
	default:
		http.NotFound(w, r)
	}
}

// addRun adds a run whose job of group "sources" ended with conclusion and left the artifact
// of key.
func (g *formalArtifactsAPI) addRun(id, key, conclusion, workflow string, fork, expired bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	head := 7
	if fork {
		head = 8
	}
	g.artifacts = append(g.artifacts, map[string]any{"name": "formal-inputs-sources-" + key, "expired": expired,
		"created_at":   "2026-12-29T10:00:" + id[len(id)-2:] + "Z",
		"workflow_run": map[string]any{"id": json.Number(id), "repository_id": 7, "head_repository_id": head}})
	g.runs[id] = map[string]any{"id": json.Number(id), "path": workflow}
	g.jobs[id] = []map[string]any{{"name": "formal-models / TLC (quick, sources)", "conclusion": conclusion}}
}

func TestAFormalJobReusesOnlyAPassingRunOfThisRepositoryWithItsKey(t *testing.T) {
	tools := formalInputsTools(t, "", "")
	repo := formalInputsRepo(t, nil)
	key, _ := formalFind(t, tools, repo, "false", nil)
	ci := ".github/workflows/ci.yml"
	cases := []struct {
		name  string
		setup func(g *formalArtifactsAPI)
		prior string
	}{
		{"no run left the key", func(g *formalArtifactsAPI) { g.addRun("1000000001", "0"+key["key"][1:], "success", ci, false, false) }, "none"},
		{"a passing run left it", func(g *formalArtifactsAPI) { g.addRun("1000000002", key["key"], "success", ci, false, false) }, "1000000002"},
		{"the newest of two", func(g *formalArtifactsAPI) {
			g.addRun("1000000011", key["key"], "success", ci, false, false)
			g.addRun("1000000012", key["key"], "success", ci, false, false)
		}, "1000000012"},
		{"the job failed in that run", func(g *formalArtifactsAPI) { g.addRun("1000000003", key["key"], "failure", ci, false, false) }, "none"},
		{"a fork's run", func(g *formalArtifactsAPI) { g.addRun("1000000004", key["key"], "success", ci, true, false) }, "none"},
		{"the artifact expired", func(g *formalArtifactsAPI) { g.addRun("1000000005", key["key"], "success", ci, false, true) }, "none"},
		{"another workflow", func(g *formalArtifactsAPI) {
			g.addRun("1000000006", key["key"], "success", ".github/workflows/other.yml", false, false)
		}, "none"},
		{"the run asking", func(g *formalArtifactsAPI) { g.addRun("1000000099", key["key"], "success", ci, false, false) }, "none"},
		{"the API cannot be read", func(g *formalArtifactsAPI) {
			g.addRun("1000000007", key["key"], "success", ci, false, false)
			g.broken = true
		}, "none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := &formalArtifactsAPI{runs: map[string]map[string]any{}, jobs: map[string][]map[string]any{}}
			c.setup(g)
			server := httptest.NewServer(g)
			defer server.Close()
			env := map[string]string{"GITHUB_API_URL": server.URL, "GITHUB_REPOSITORY": "getloopscale/loop-runtime",
				"GITHUB_TOKEN": "t", "GITHUB_RUN_ID": "1000000099"}
			shadow, log := formalFind(t, tools, repo, "false", env)
			if shadow["prior"] != c.prior || shadow["reused"] != "false" {
				t.Fatalf("shadow: prior=%s reused=%s, want prior=%s reused=false\n%s", shadow["prior"], shadow["reused"], c.prior, log)
			}
			applied, log := formalFind(t, tools, repo, "true", env)
			want := "false"
			if c.prior != "none" {
				want = c.prior
			}
			if applied["reused"] != want {
				t.Fatalf("applied: reused=%s, want %s\n%s", applied["reused"], want, log)
			}
			if c.prior != "none" {
				if line := "would reuse " + c.prior + " for key " + key["key"]; !strings.Contains(shadowLog(t, tools, repo, env), line) {
					t.Errorf("the shadow log does not say %q", line)
				}
				if line := "reused result of " + c.prior + " for key " + key["key"]; !strings.Contains(log, line) {
					t.Errorf("the applied log does not say %q:\n%s", line, log)
				}
			}
		})
	}
}

func shadowLog(t *testing.T, tools, repo string, env map[string]string) string {
	t.Helper()
	_, log := formalFind(t, tools, repo, "false", env)
	return log
}

// verify passes only when fanotify watched to the end and every tracked file the checks
// opened is in the key.
func TestAFormalResultIsRecordedOnlyWhenEveryFileItsChecksReadIsInTheKey(t *testing.T) {
	tools := formalInputsTools(t, "", "")
	repo := formalInputsRepo(t, nil)
	found, _ := formalFind(t, tools, repo, "false", nil)
	cases := []struct {
		name       string
		opened     []string
		status     string
		recordable string
		fails      bool
	}{
		{"the files of the key, one the job wrote and git's own", []string{"formal/sources/Root.tla", "formal/sources/Mid.tla",
			"formal/sources/Leaf.tla", "formal/sources/a.cfg", "formal/tools/tla2tools.jar", "formal/sources/check.sh",
			"formal/sources", "formal/sources/states/x.st", ".git/HEAD"}, "complete", "true", false},
		{"a module of another group", []string{"formal/sources/Root.tla", "formal/sources/Other.tla"}, "complete", "false", true},
		{"another directory", []string{"formal/sources", "formal/tools"}, "complete", "false", true},
		{"a watch the kernel cut short", []string{"formal/sources/Root.tla"}, "the kernel dropped events (queue overflow)", "false", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			observed := filepath.Join(t.TempDir(), "opened")
			if err := os.WriteFile(observed, []byte(strings.Join(c.opened, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(observed+".status", []byte(c.status+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("python3", filepath.Join(tools, "formal_group_inputs.py"), "verify", "--inputs", found["inputs"],
				"--observed", observed, "--root", repo)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if (err != nil) != c.fails {
				t.Fatalf("verify: err = %v, want failure %v\n%s", err, c.fails, stderr.String())
			}
			if got := strings.TrimSpace(stdout.String()); got != "recordable="+c.recordable {
				t.Fatalf("verify printed %q, want recordable=%s\n%s", got, c.recordable, stderr.String())
			}
			if c.fails && !strings.Contains(stderr.String(), c.opened[len(c.opened)-1]) {
				t.Errorf("the failure does not name %s:\n%s", c.opened[len(c.opened)-1], stderr.String())
			}
		})
	}
}

// formal.yml's group job runs the checks unless it reused a result, records a result only
// after verify, and reuses only on a pull request with FORMAL_GROUP_REUSE on.
func TestFormalJobsReuseOnlyOnAPullRequestWithTheSwitchOn(t *testing.T) {
	find := formalStep(t, "group", "Find a result with the same inputs")
	if got, want := find.Env["APPLY"], "${{ github.event_name == 'pull_request' && vars.FORMAL_GROUP_REUSE == 'on' }}"; got != want {
		t.Errorf("APPLY of %q = %q, want %q", find.Name, got, want)
	}
	for _, name := range []string{"Watch what the checks read", "Check the models of the group", "Hold what the checks read to the key"} {
		// ... and only when the merge group touches the group (TestAFormalGroupRunsUnlessTheMergeGroupLeavesItUntouched).
		if got := formalStep(t, "group", name).If; got != "steps.inputs.outputs.reused == 'false' && steps.touched.outputs.touched == 'true'" {
			t.Errorf("step %q runs if %q, want only when nothing was reused and the group is touched", name, got)
		}
	}
	var record ciStep
	for _, step := range ciJobs(t, "formal.yml")["group"].Steps {
		if name, _ := step.With["name"].(string); strings.HasPrefix(name, "formal-inputs-") {
			record = step
		}
	}
	if record.If != "steps.verify.outputs.recordable == 'true'" {
		t.Errorf("the formal-inputs artifact is uploaded if %q, want only after verify said recordable", record.If)
	}
	java := ""
	for _, step := range ciJobs(t, "formal.yml")["group"].Steps {
		if strings.HasPrefix(step.Uses, "actions/setup-java@") {
			java, _ = step.With["java-version"].(string)
		}
	}
	if !strings.Contains(java, "+") {
		t.Errorf("setup-java's java-version is %q, want an exact build (major.minor.patch+build): it enters the key", java)
	}
}

// passed-groups.sh accepts a proof that names the run whose result the job reused, and
// nothing else after the commit.
func TestFormalProofsMayNameTheRunTheyReused(t *testing.T) {
	commit := checkedOutCommit(t)
	for suffix, ok := range map[string]bool{" reused 52560377895": true, " reused": false, " reused abc": false, " ran": false} {
		dir := writeProofs(t, func(script string) string { return script + " quick " + commit })
		first := ""
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) == 0 {
			t.Fatalf("proofs: %v", err)
		}
		first = filepath.Join(dir, entries[0].Name())
		body, err := os.ReadFile(first) //nolint:gosec // G304: the test's own file
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(first, []byte(strings.TrimRight(string(body), "\n")+suffix+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bash", filepath.Join(repoRoot(), "formal", "passed-groups.sh"), dir, commit).CombinedOutput()
		if (err == nil) != ok {
			t.Errorf("a proof ending in %q: passed = %v, want %v\n%s", suffix, err == nil, ok, out)
		}
		if ok && !strings.Contains(string(out), "reused from an earlier run") {
			t.Errorf("passed-groups.sh does not say which groups were reused:\n%s", out)
		}
	}
}

// reuse-audit in ci.yml reads formal.yml's answers from the names of the run's
// formal-shadow-<group>-<prior run or none>-<status> artifacts, and opens an issue where a job
// failed with the inputs of a run that passed.
func TestReuseAuditOpensAnIssueWhereAFormalJobFailedWithAReusableKey(t *testing.T) {
	var step ciStep
	for _, s := range ciJobs(t, "ci.yml")["reuse-audit"].Steps {
		if s.Name == "Hold each answer to the job's result" {
			step = s
		}
	}
	if step.Run == "" {
		t.Fatal("ci.yml's reuse-audit has no step \"Hold each answer to the job's result\"")
	}
	cases := []struct {
		name      string
		artifacts []string
		issue     string // a text the issue must hold, "" for no issue
	}{
		{"a failed job whose key a passing run left", []string{"formal-passed-runs-late", "formal-shadow-runs-late-52560377895-failure",
			"formal-shadow-delivery-none-success"}, "formal group runs-late failed where run 52560377895 passed with the same inputs"},
		{"a failed job no run had the key of", []string{"formal-shadow-status-version-none-failure"}, ""},
		{"a passing job with a reusable key", []string{"formal-shadow-apply-design-scale-pause-two-52560377895-success"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var issues []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runs/77/artifacts"):
					list := []map[string]any{}
					if r.URL.Query().Get("page") == "1" {
						for _, name := range c.artifacts {
							list = append(list, map[string]any{"name": name})
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"artifacts": list})
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues"):
					_, _ = w.Write([]byte("[]"))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues"):
					var body struct{ Body string }
					_ = json.NewDecoder(r.Body).Decode(&body)
					issues = append(issues, body.Body)
					_, _ = w.Write([]byte(`{"number": 1}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TOKEN=t", "RUN_URL=https://github.test/runs/77", "EVENT=workflow_dispatch",
				"GITHUB_API_URL=" + server.URL, "GITHUB_REPOSITORY=getloopscale/loop-runtime", "GITHUB_RUN_ID=77", "GITHUB_SHA=abc",
				"GITHUB_STEP_SUMMARY=" + filepath.Join(t.TempDir(), "summary"),
				"ANSWERS=tenant-isolation|run|success|recorded:run declared:run reference:-\n"}
			out, err := cmd.CombinedOutput()
			mu.Lock()
			defer mu.Unlock()
			if c.issue == "" {
				if err != nil || len(issues) != 0 {
					t.Fatalf("err = %v, issues = %q; want a pass with no issue:\n%s", err, issues, out)
				}
				return
			}
			if len(issues) != 1 || !strings.Contains(issues[0], c.issue) || !strings.Contains(string(out), "::error::"+c.issue) {
				t.Fatalf("err = %v, issues = %q; want an error and one issue saying %q:\n%s", err, issues, c.issue, out)
			}
		})
	}
}
