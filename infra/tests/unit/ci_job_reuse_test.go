// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The merge queue reuses a job's verdict from an earlier run only when every input that run
// recorded has the same value at the merge group's head (.github/scripts/ci_job_inputs.py and
// the per-job part of ci_prior_verdict.py). These tests record a passing run in a real git
// repository, serve it from a fake GitHub API, and change one input of each kind at the head:
// each change must answer "run". The mutants then break the scripts one input kind at a time,
// and the same table must catch each of them.

package unit

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

const reuseCI = `name: CI
on:
  merge_group:
jobs:
  tenant-isolation:
    runs-on: ubuntu-latest
    steps:
      # Checks out the tree.
      - uses: ./loop-runtime/.github/actions/act
      - run: go test ./a/
  operator-kind:
    uses: ./.github/workflows/operator-apply-kind.yml
  other:
    runs-on: ubuntu-latest
`

var reuseBase = map[string]string{
	".github/workflows/ci.yml":                  reuseCI,
	".github/workflows/operator-apply-kind.yml": "jobs:\n  kind:\n    steps:\n      - run: kind\n",
	".github/actions/act/action.yml":            "runs:\n  using: composite\n  steps:\n    - uses: ./loop-runtime/.github/actions/inner\n",
	".github/actions/inner/action.yml":          "runs:\n  using: composite\n",
	"api/go.mod":                                "module example.com/api\n\ngo 1.22\n",
	"api/a/a.go":                                "package a\n\nimport \"example.com/api/b\"\n\nfunc A() int { return b.B() }\n",
	"api/a/a_test.go":                           "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = A() }\n",
	"api/b/b.go":                                "package b\n\nfunc B() int { return 1 }\n",
	"api/unused/u.go":                           "package unused\n",
	"data/fixtures/read.json":                   "{}\n",
	"data/elsewhere/other.json":                 "{}\n",
	"README.md":                                 "readme\n",
}

// What the fake run of tenant-isolation and operator-kind read, as fanotify would have seen it.
var reuseObserved = []string{"api/a/a.go", "api/a/a_test.go", "data/fixtures/read.json", ".git/HEAD", ".git/packed-refs"}

type reuseRepo struct {
	dir    string
	remote string // a bare repository whose tags are "the remote's"
	base   string
	heads  map[string]string // case name -> commit
}

func reuseGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != ".git" {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	for path, content := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *reuseRepo) commit(t *testing.T, files map[string]string, message string) string {
	t.Helper()
	writeTree(t, r.dir, files)
	reuseGit(t, r.dir, "add", "-A")
	reuseGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", message)
	return reuseGit(t, r.dir, "rev-parse", "HEAD")
}

// reuseHeadChanges: each case's head differs from the recorded commit by these files (an empty
// value removes the file), with the answer each job must get.
var reuseHeadChanges = []struct {
	name     string
	change   map[string]string
	tenant   string // recorded answer for tenant-isolation
	kind     string // recorded answer for operator-kind
	declared string // declared answer for tenant-isolation, "" to not check
}{
	{name: "nothing changed", tenant: "reused", kind: "reused", declared: "reused"},
	{name: "a file nothing reads", change: map[string]string{"README.md": "changed\n"}, tenant: "reused", kind: "reused", declared: "reused"},
	{name: "a package outside the go closure", change: map[string]string{"api/unused/u.go": "package unused\n\n// x\n"},
		tenant: "reused", kind: "reused"},
	{name: "a file the job read", change: map[string]string{"data/fixtures/read.json": "{\"a\":1}\n"}, tenant: "run", kind: "run", declared: "reused"},
	{name: "the file the job read removed", change: map[string]string{"data/fixtures/read.json": ""}, tenant: "run", kind: "run"},
	{name: "a file added next to one the job read", change: map[string]string{"data/fixtures/new.json": "{}\n"}, tenant: "run", kind: "run"},
	{name: "a file in a directory nothing reads", change: map[string]string{"data/elsewhere/new.json": "{}\n"}, tenant: "reused", kind: "reused"},
	{name: "a dependency in the go closure the job did not open", change: map[string]string{"api/b/b.go": "package b\n\nfunc B() int { return 2 }\n"},
		tenant: "run", kind: "reused", declared: "run"},
	{name: "the module's go.mod", change: map[string]string{"api/go.mod": "module example.com/api\n\ngo 1.23\n"}, tenant: "run", kind: "reused"},
	{name: "the job's block", change: map[string]string{".github/workflows/ci.yml": strings.Replace(reuseCI, "go test ./a/", "go test -race ./a/", 1)},
		tenant: "run", kind: "reused", declared: "run"},
	{name: "a comment of the job's block", change: map[string]string{".github/workflows/ci.yml": strings.Replace(reuseCI, "# Checks out the tree.", "# Checks out the whole tree.", 1)},
		tenant: "reused", kind: "reused", declared: "reused"},
	{name: "another job's block", change: map[string]string{".github/workflows/ci.yml": strings.Replace(reuseCI, "  other:\n    runs-on: ubuntu-latest\n", "  other:\n    runs-on: ubuntu-24.04\n", 1)},
		tenant: "reused", kind: "reused", declared: "reused"},
	{name: "what every job inherits", change: map[string]string{".github/workflows/ci.yml": strings.Replace(reuseCI, "on:\n", "permissions: {contents: read}\non:\n", 1)},
		tenant: "run", kind: "run", declared: "run"},
	{name: "a local action the job uses", change: map[string]string{".github/actions/act/action.yml": reuseBase[".github/actions/act/action.yml"] + "    - run: true\n      shell: bash\n"},
		tenant: "run", kind: "reused"},
	{name: "an action that action uses", change: map[string]string{".github/actions/inner/action.yml": "runs:\n  using: composite\n  steps: []\n"},
		tenant: "run", kind: "reused"},
	{name: "the workflow the job calls", change: map[string]string{".github/workflows/operator-apply-kind.yml": "jobs:\n  kind:\n    steps:\n      - run: kind --v\n"},
		tenant: "reused", kind: "run"},
}

const reuseTagCase = "a tag added on the remote"

func newReuseRepo(t *testing.T) *reuseRepo {
	t.Helper()
	root := t.TempDir()
	// The remote whose tags the scripts read: $GITHUB_SERVER_URL/$GITHUB_REPOSITORY.git.
	r := &reuseRepo{dir: filepath.Join(root, "work"), remote: filepath.Join(root, "srv", "getloopscale", "loop-runtime.git"), heads: map[string]string{}}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	reuseGit(t, r.dir, "init", "-q", "-b", "main")
	r.base = r.commit(t, reuseBase, "base")
	for _, c := range reuseHeadChanges {
		reuseGit(t, r.dir, "checkout", "-q", "-B", "case", r.base)
		files := withFiles(reuseBase, c.change)
		r.heads[c.name] = r.commit(t, files, c.name)
	}
	reuseGit(t, r.dir, "checkout", "-q", "--detach", r.base)
	cmd := exec.Command("git", "clone", "-q", "--bare", r.dir, r.remote)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone --bare: %v\n%s", err, out)
	}
	return r
}

// reuseScripts copies the two scripts, with one replacement applied (a mutant) or none.
func reuseScripts(t *testing.T, file, old, replacement string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"ci_job_inputs.py", "ci_prior_verdict.py"} {
		body, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if name == file {
			if strings.Count(text, old) != 1 {
				t.Fatalf("mutant target %q appears %d times in %s, want once: update the mutant", old, strings.Count(text, old), name)
			}
			text = strings.Replace(text, old, replacement, 1)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (r *reuseRepo) env() []string {
	return append(os.Environ(), "GITHUB_SERVER_URL=file://"+filepath.Dir(filepath.Dir(r.remote)), "GITHUB_REPOSITORY=getloopscale/loop-runtime",
		"GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
}

// record runs `ci_job_inputs.py record` for one shard at the checked-out base, with the
// observed paths and a watch status.
func (r *reuseRepo) record(t *testing.T, scripts, job, check, status string, observed []string, goSpecs ...string) []byte {
	t.Helper()
	var extra []string
	for _, spec := range goSpecs {
		extra = append(extra, "--go", spec)
	}
	return r.recordWith(t, scripts, job, check, status, observed, extra...)
}

// recordWith is record with the arguments after --out given as they are.
func (r *reuseRepo) recordWith(t *testing.T, scripts, job, check, status string, observed []string, extra ...string) []byte {
	t.Helper()
	tmp := t.TempDir()
	out := filepath.Join(tmp, "observed")
	if err := os.WriteFile(out, []byte(strings.Join(observed, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out+".status", []byte(status+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(scripts, "ci_job_inputs.py"), "record", "--job", job, "--check-name", check,
		"--root", r.dir, "--observed", out, "--out", filepath.Join(tmp, "record.json")}
	args = append(args, extra...)
	cmd := exec.Command("python3", args...)
	cmd.Env = r.env()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("record: %v\n%s", err, output)
	}
	body, err := os.ReadFile(filepath.Join(tmp, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// reuseAPI serves runs of ci.yml, their jobs and artifacts, and a pull request.
type reuseAPI struct {
	mu        sync.Mutex
	runs      []map[string]any
	jobs      map[string][]map[string]any
	artifacts map[string][]map[string]any
	zips      map[string][]byte
	pulls     map[string]string
	broken    bool
	server    *httptest.Server
}

func newReuseAPI(t *testing.T) *reuseAPI {
	g := &reuseAPI{jobs: map[string][]map[string]any{}, artifacts: map[string][]map[string]any{}, zips: map[string][]byte{}, pulls: map[string]string{}}
	g.server = httptest.NewServer(g)
	t.Cleanup(g.server.Close)
	return g
}

// addRun records a run with the given shards (job name -> conclusion) and their records.
func (g *reuseAPI) addRun(id, event, headSHA, repo, created string, shards map[string]string, records map[string][]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runs = append(g.runs, map[string]any{"id": json.Number(id), "event": event, "head_sha": headSHA, "created_at": created,
		"path": ".github/workflows/ci.yml", "head_repository": map[string]any{"full_name": repo}, "html_url": "https://github.test/runs/" + id})
	names := make([]string, 0, len(shards))
	for name := range shards {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		g.jobs[id] = append(g.jobs[id], map[string]any{"name": name, "conclusion": shards[name]})
	}
	for name, body := range records {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		f, _ := w.Create("record.json")
		_, _ = f.Write(body)
		_ = w.Close()
		artifactID := fmt.Sprintf("%s%d", id, len(g.zips))
		g.zips[artifactID] = buf.Bytes()
		g.artifacts[id] = append(g.artifacts[id], map[string]any{"id": json.Number(artifactID), "name": name, "expired": false})
	}
}

func (g *reuseAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.broken {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if strings.HasPrefix(r.URL.Path, "/storage/") {
		// Storage behind the redirect must never see the token.
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "a token reached the storage", http.StatusForbidden)
			return
		}
		_, _ = w.Write(g.zips[strings.TrimPrefix(r.URL.Path, "/storage/")])
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/repos/getloopscale/loop-runtime/")
	firstPage := r.URL.Query().Get("page") == "" || r.URL.Query().Get("page") == "1"
	switch {
	case path == "actions/workflows/ci.yml/runs":
		runs := []map[string]any{}
		sha := r.URL.Query().Get("head_sha")
		for _, run := range g.runs {
			if firstPage && (sha == "" || run["head_sha"] == sha) {
				runs = append(runs, run)
			}
		}
		write(map[string]any{"workflow_runs": runs})
	case strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/jobs"):
		jobs := []map[string]any{}
		if firstPage {
			jobs = g.jobs[strings.TrimSuffix(strings.TrimPrefix(path, "actions/runs/"), "/jobs")]
		}
		write(map[string]any{"jobs": jobs})
	case strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/artifacts"):
		artifacts := []map[string]any{}
		if firstPage {
			artifacts = g.artifacts[strings.TrimSuffix(strings.TrimPrefix(path, "actions/runs/"), "/artifacts")]
		}
		write(map[string]any{"artifacts": artifacts})
	case strings.HasPrefix(path, "actions/artifacts/") && strings.HasSuffix(path, "/zip"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "actions/artifacts/"), "/zip")
		http.Redirect(w, r, g.server.URL+"/storage/"+id, http.StatusFound)
	case strings.HasPrefix(path, "pulls/"):
		sha, ok := g.pulls[strings.TrimPrefix(path, "pulls/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(map[string]any{"head": map[string]any{"sha": sha}})
	default:
		http.NotFound(w, r)
	}
}

// jobVerdicts runs ci_prior_verdict.py at head and returns its outputs.
func (r *reuseRepo) jobVerdicts(t *testing.T, scripts string, g *reuseAPI, head, event, reuse, headRef string) map[string]string {
	t.Helper()
	cmd := exec.Command("python3", filepath.Join(scripts, "ci_prior_verdict.py"))
	cmd.Env = append(r.env(), "GITHUB_API_URL="+g.server.URL, "GITHUB_TOKEN=test",
		"GITHUB_RUN_ID=999", "HEAD_SHA="+head, "CANDIDATES=", "GITHUB_EVENT_NAME="+event, "JOB_REUSE="+reuse,
		"MERGE_GROUP_HEAD_REF="+headRef, "REPO_DIR="+r.dir)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci_prior_verdict.py: %v\n%s", err, stderr.String())
	}
	outputs := map[string]string{"stderr": stderr.String()}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		outputs[k] = v
	}
	return outputs
}

// shadow reads one answer ("recorded" or "declared") out of a shadow_<job> output.
func shadow(outputs map[string]string, job, variant string) string {
	for _, field := range strings.Fields(outputs["shadow_"+job]) {
		if v, ok := strings.CutPrefix(field, variant+":"); ok {
			return v
		}
	}
	return ""
}

const (
	tenantCheck = "tenant-isolation"
	kindCheck   = "operator guards against a kind cell (cell-0)"
)

// recordedRun records tenant-isolation and operator-kind passing at the base, as one merge
// group run.
func recordedRun(t *testing.T, r *reuseRepo, scripts string, g *reuseAPI) {
	t.Helper()
	tenant := r.record(t, scripts, "tenant-isolation", tenantCheck, "complete", reuseObserved, "api|off||./a/")
	kind := r.record(t, scripts, "operator-kind", kindCheck, "complete", reuseObserved)
	g.addRun("100", "merge_group", r.base, "getloopscale/loop-runtime", "2026-12-29T10:00:00Z",
		map[string]string{tenantCheck: "success", "operator-kind / " + kindCheck: "success", "CI gate": "success"},
		map[string][]byte{"ci-inputs-tenant-isolation--main": tenant, "ci-inputs-operator-kind--cell-0": kind})
}

// reuseTable runs every head change against one recorded run and returns what went wrong.
func reuseTable(t *testing.T, r *reuseRepo, scripts string) []string {
	t.Helper()
	g := newReuseAPI(t)
	recordedRun(t, r, scripts, g)
	var wrong []string
	for _, c := range reuseHeadChanges {
		{
			out := r.jobVerdicts(t, scripts, g, r.heads[c.name], "merge_group", "", "")
			got := []string{shadow(out, "tenant_isolation", "recorded"), shadow(out, "operator_kind", "recorded")}
			if got[0] != c.tenant || got[1] != c.kind {
				wrong = append(wrong, fmt.Sprintf("%s: tenant-isolation %s, operator-kind %s, want %s and %s\n%s", c.name, got[0], got[1], c.tenant, c.kind, out["stderr"]))
			}
			if c.declared != "" && shadow(out, "tenant_isolation", "declared") != c.declared {
				wrong = append(wrong, fmt.Sprintf("%s: declared answer %s, want %s", c.name, shadow(out, "tenant_isolation", "declared"), c.declared))
			}
			if out["tenant_isolation"] != "run" || out["operator_kind"] != "run" {
				wrong = append(wrong, fmt.Sprintf("%s: a verdict was applied with JOB_REUSE off: %v", c.name, out))
			}
		}
	}
	// A tag added on the remote: the job read git's refs, so the tags are an input.
	reuseGit(t, r.remote, "tag", "v9.9.9", r.base)
	out := r.jobVerdicts(t, scripts, g, r.base, "merge_group", "", "")
	reuseGit(t, r.remote, "tag", "-d", "v9.9.9")
	if shadow(out, "tenant_isolation", "recorded") != "run" {
		wrong = append(wrong, reuseTagCase+": tenant-isolation reused after the remote's tags changed\n"+out["stderr"])
	}
	sort.Strings(wrong)
	return wrong
}

func TestJobVerdictIsReusedOnlyWhenEveryRecordedInputIsUnchanged(t *testing.T) {
	r := newReuseRepo(t)
	scripts := reuseScripts(t, "", "", "")
	for _, problem := range reuseTable(t, r, scripts) {
		t.Error(problem)
	}
}

// Each mutant drops one kind of input, or one check, from the scripts. The table above must
// catch every one of them.
var reuseMutants = []struct{ name, file, old, replacement string }{
	{"files compared by name only", "ci_job_inputs.py", `return f"{mode}:{oid}"`, `return f"{mode}"`},
	{"directory listings ignored", "ci_job_inputs.py", `return "names:" + names_hash(self.children.get(path, []))`, `return "names"`},
	{"the directory of each file read left out", "ci_job_inputs.py", `            keys.add(f"p:{os.path.dirname(rel)}")
`, ""},
	{"the go closure left out", "ci_job_inputs.py", `            keys |= go_keys(root, spec)`, `            pass`},
	{"go.mod files left out of the closure", "ci_job_inputs.py", `            for name in ("go.mod", "go.sum", "go.work", "go.work.sum"):`, `            for name in ():`},
	{"the job's block left out", "ci_job_inputs.py", `    keys = {f"b:{spec['workflow']}#jobs.{job}"}`, `    keys = set()`},
	{"comments of the block compared", "ci_job_inputs.py", `kept = [l for l in lines[:start] + lines[i:end] if not l.lstrip().startswith("#")]`, `kept = lines[:start] + lines[i:end]`},
	{"the header above jobs left out", "ci_job_inputs.py", `kept = [l for l in lines[:start] + lines[i:end] if not l.lstrip().startswith("#")]`, `kept = [l for l in lines[i:end] if not l.lstrip().startswith("#")]`},
	{"local actions left out", "ci_job_inputs.py", `            keys.add(f"t:{action}")`, `            pass`},
	{"actions used by actions left out", "ci_job_inputs.py", `                    texts.append(body)`, `                    pass`},
	{"the called workflow left out", "ci_job_inputs.py", `        keys.add(f"p:{spec['calls']}")`, `        pass`},
	{"git's refs read without the tags", "ci_job_inputs.py", `                    keys.add("g:tags")`, `                    pass`},
	{"recorded values not compared", "ci_prior_verdict.py", `                if head_tree.value(key) != value:
                    recorded = f"run: {key} differs"`, `                if False:
                    recorded = f"run: {key} differs"`},
	{"a reuse applied with the switch off", "ci_prior_verdict.py", `apply = env.get("JOB_REUSE") == "on" and env.get("GITHUB_EVENT_NAME") == "merge_group"`, `apply = True`},
}

func TestJobReuseMutantsAreCaught(t *testing.T) {
	if testing.Short() {
		t.Skip("the mutants run the whole table once each")
	}
	for _, m := range reuseMutants {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			// A repository of its own: the table adds a tag on the remote.
			r := newReuseRepo(t)
			scripts := reuseScripts(t, m.file, m.old, m.replacement)
			problems := reuseTable(t, r, scripts)
			if len(problems) == 0 {
				t.Errorf("mutant %q survived: every case answered as without it", m.name)
				return
			}
			t.Logf("caught: %s", strings.SplitN(problems[0], "\n", 2)[0])
		})
	}
}

// The run a verdict comes from: it must have passed, left a complete record for every shard,
// be a full-tier run or this merge group's own pull request run, and not come from a fork.
func TestJobVerdictComesOnlyFromATrustedPassingRun(t *testing.T) {
	r := newReuseRepo(t)
	scripts := reuseScripts(t, "", "", "")
	tenant := r.record(t, scripts, "tenant-isolation", tenantCheck, "complete", reuseObserved, "api|off||./a/")
	overflowed := r.record(t, scripts, "tenant-isolation", tenantCheck, "the kernel dropped events (queue overflow)", reuseObserved, "api|off||./a/")
	notWatched := r.record(t, scripts, "tenant-isolation", tenantCheck, "fanotify_init: Operation not permitted", reuseObserved, "api|off||./a/")
	repo := "getloopscale/loop-runtime"
	const prHead = "1111111111111111111111111111111111111111"
	cases := []struct {
		name    string
		setup   func(g *reuseAPI)
		headRef string
		want    string
	}{
		{"a merge group whose job passed", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "", "reused"},
		{"a push whose job passed", func(g *reuseAPI) {
			g.addRun("1", "push", r.base, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "", "reused"},
		{"the job failed", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "failure"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "", "run"},
		{"the job passed but left no record", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "success"}, nil)
		}, "", "run"},
		{"the watch overflowed", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": overflowed})
		}, "", "run"},
		{"fanotify could not run", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": notWatched})
		}, "", "run"},
		{"a fork's run", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, "someone/loop-runtime", "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "", "run"},
		{"the pull request run of this merge group's pull request", func(g *reuseAPI) {
			g.pulls["42"] = prHead
			g.addRun("1", "pull_request", prHead, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "refs/heads/gh-readonly-queue/develop/pr-42-" + strings.Repeat("a", 40), "reused"},
		{"another pull request's run", func(g *reuseAPI) {
			g.pulls["42"] = prHead
			g.addRun("1", "pull_request", "2222222222222222222222222222222222222222", repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
		}, "refs/heads/gh-readonly-queue/develop/pr-42-" + strings.Repeat("a", 40), "run"},
		{"the newest run failed, an older one passed", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "2026-12-29T09:00:00Z", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
			g.addRun("2", "merge_group", r.base, repo, "2026-12-29T10:00:00Z", map[string]string{tenantCheck: "failure"}, nil)
		}, "", "reused"},
		{"the API cannot be read", func(g *reuseAPI) {
			g.addRun("1", "merge_group", r.base, repo, "1", map[string]string{tenantCheck: "success"}, map[string][]byte{"ci-inputs-tenant-isolation--main": tenant})
			g.broken = true
		}, "", "run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newReuseAPI(t)
			c.setup(g)
			out := r.jobVerdicts(t, scripts, g, r.base, "merge_group", "on", c.headRef)
			if got := shadow(out, "tenant_isolation", "recorded"); got != c.want {
				t.Errorf("recorded answer %s, want %s\n%s", got, c.want, out["stderr"])
			}
			if out["tenant_isolation"] != c.want {
				t.Errorf("with CI_JOB_REUSE on, tenant_isolation=%s, want %s", out["tenant_isolation"], c.want)
			}
			if c.want == "reused" && !strings.Contains(out["shadow_tenant_isolation"], "reference:https://github.test/runs/1") {
				t.Errorf("a reuse does not name the run it came from: %s", out["shadow_tenant_isolation"])
			}
		})
	}
}

// A verdict is applied only in a merge group with the switch on: a dispatch (the nightly run
// without reuse) and a merge group with the switch off only report.
func TestJobVerdictIsAppliedOnlyInAMergeGroupWithTheSwitchOn(t *testing.T) {
	r := newReuseRepo(t)
	scripts := reuseScripts(t, "", "", "")
	g := newReuseAPI(t)
	recordedRun(t, r, scripts, g)
	for _, c := range []struct{ event, reuse, want string }{
		{"merge_group", "on", "reused"}, {"merge_group", "", "run"}, {"merge_group", "off", "run"}, {"workflow_dispatch", "on", "run"},
	} {
		out := r.jobVerdicts(t, scripts, g, r.base, c.event, c.reuse, "")
		if out["tenant_isolation"] != c.want || shadow(out, "tenant_isolation", "recorded") != "reused" {
			t.Errorf("%s with JOB_REUSE=%q: applied %s (shadow %s), want applied %s and shadow reused",
				c.event, c.reuse, out["tenant_isolation"], out["shadow_tenant_isolation"], c.want)
		}
		if c.event == "workflow_dispatch" && (out["tree"] != "run" || out["formal"] != "run") {
			t.Errorf("a dispatch reused a group: tree=%s formal=%s", out["tree"], out["formal"])
		}
	}
}

// What a reusable job's steps compute must not depend on the event: a verdict recorded on a
// pull request is reused in a merge group. The job-level `if` may read the event; nothing below.
func TestReusableJobsDoNotReadTheEvent(t *testing.T) {
	forbidden := []string{"github.event", "github.base_ref", "github.head_ref", "github.ref", "github.sha", "github.run_"}
	check := func(where string, job ciJob) {
		body, err := json.Marshal(struct {
			Steps []ciStep
			With  map[string]any
		}{job.Steps, job.With})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range forbidden {
			if strings.Contains(string(body), f) {
				t.Errorf("%s reads %s, so its verdict depends on the event and must not be reused", where, f)
			}
		}
	}
	ci := ciJobs(t, "ci.yml")
	for _, name := range []string{"tenant-isolation", "operator-admission", "operator-kind"} {
		job, ok := ci[name]
		if !ok {
			t.Fatalf("ci.yml has no job %s", name)
		}
		check("ci.yml "+name, job)
	}
	for name, job := range ciJobs(t, "operator-apply-kind.yml") {
		check("operator-apply-kind.yml "+name, job)
	}
}

// Every shard of a reusable job watches what it reads before anything but the checkout, and
// records and uploads it as its last steps, under the artifact name prior-verdict looks for.
func TestReusableJobsRecordWhatTheyRead(t *testing.T) {
	type shard struct{ workflow, job, artifact string }
	for _, s := range []shard{
		{"ci.yml", "tenant-isolation", "ci-inputs-tenant-isolation--main"},
		{"ci.yml", "operator-admission", "ci-inputs-operator-admission--${{ matrix.shard }}"},
		{"operator-apply-kind.yml", "kind", "ci-inputs-operator-kind--${{ matrix.shard }}"},
		{"operator-apply-kind.yml", "spread", "ci-inputs-operator-kind--spread"},
	} {
		job := ciJobs(t, s.workflow)[s.job]
		steps := job.Steps
		if len(steps) < 4 {
			t.Fatalf("%s %s has %d steps", s.workflow, s.job, len(steps))
		}
		if !strings.HasPrefix(steps[0].Uses, "actions/checkout@") || !strings.Contains(steps[1].Run, "ci_job_inputs.py start") {
			t.Errorf("%s %s: the watch is not the step right after the checkout", s.workflow, s.job)
		}
		var record, upload int = -1, -1
		for i, step := range steps {
			if strings.Contains(step.Run, "ci_job_inputs.py record") {
				record = i
			}
			if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && fmt.Sprint(step.With["name"]) == s.artifact {
				upload = i
			}
		}
		if record < 0 || upload != record+1 {
			t.Errorf("%s %s: record at step %d, upload of %s at %d; want the upload right after the record", s.workflow, s.job, record, s.artifact, upload)
			continue
		}
		for _, step := range steps[upload+1:] {
			// Only the report of a failure, or of the shard's pass, which reads nothing.
			if step.ID != "passed" && !strings.HasPrefix(strings.TrimSpace(step.If), "failure()") {
				t.Errorf("%s %s: step %q runs after the record, so the record would not say what the job read", s.workflow, s.job, step.Name)
			}
		}
		if steps[record].If != "" && s.workflow == "ci.yml" {
			t.Errorf("%s %s: the record has a condition %q", s.workflow, s.job, steps[record].If)
		}
	}
}

// A record told the run is not reusable says so, with the reason, over a complete watch: a run
// scoped to a merge group's changes says it this way, since the watch's status file is the
// watcher's and the job may not write it.
func TestARecordToldItIsNotReusableIsIncomplete(t *testing.T) {
	r := newReuseRepo(t)
	scripts := reuseScripts(t, "", "", "")
	for _, c := range []struct {
		extra    []string
		complete bool
		reason   string
	}{
		{nil, true, ""},
		{[]string{"--not-reusable", "scoped to the merge group's changes"}, false, "scoped to the merge group's changes"},
	} {
		var body struct {
			Complete bool   `json:"complete"`
			Reason   string `json:"reason"`
		}
		raw := r.recordWith(t, scripts, "tenant-isolation", tenantCheck, "complete", reuseObserved, append([]string{"--go", "api|off||./a/"}, c.extra...)...)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		if body.Complete != c.complete || body.Reason != c.reason {
			t.Errorf("record with %q: complete=%v reason=%q, want complete=%v reason=%q", c.extra, body.Complete, body.Reason, c.complete, c.reason)
		}
	}
}
