// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// .github/scripts/ci_scope.py lets a CI run leave work out. A wrong `true` merges or publishes a
// commit nobody tested, so each rule that can say `true` is tried here with one thing missing.

const (
	scopeRepo  = "getloopscale/loop-runtime"
	scopeMerge = "1111111111111111111111111111111111111111"
	scopeHead  = "2222222222222222222222222222222222222222"
	scopeTree  = "3333333333333333333333333333333333333333"
)

type object = map[string]any

// fakeAPI is the GitHub API as a map from path to answer. A path outside the map is a 404, and a
// value of type pages is served one page at a time.
type fakeAPI map[string]any

type pages [][]object

// run executes ci_scope.py against the fake API and returns what it printed and what it posted.
func (api fakeAPI) run(t *testing.T, command string) (printed string, posted map[string]object) {
	t.Helper()
	posted = map[string]object{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.RequestURI(), "/")
		if r.Method == http.MethodPost {
			body := object{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("POST %s: %v", path, err)
			}
			posted[path] = body
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("{}"))
			return
		}
		path, number, _ := strings.Cut(path, "&fake-page=")
		answer, ok := api[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if split, paged := answer.(pages); paged {
			at, _ := strconv.Atoi(number)
			if at+1 < len(split) {
				w.Header().Set("Link", fmt.Sprintf(`<%s/%s&fake-page=%d>; rel="next"`, server.URL, path, at+1))
			}
			answer = split[at]
		}
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	cmd := exec.Command("python3", filepath.Join(repoRoot(), ".github", "scripts", "ci_scope.py"), command) //nolint:gosec // a fixed script of this repository
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(),
		"GITHUB_API_URL="+server.URL, "GITHUB_TOKEN=fake", "GITHUB_SERVER_URL=https://github.com", //nolint:gosec // not a credential
		"GITHUB_REPOSITORY="+scopeRepo, "GITHUB_SHA="+scopeMerge, "GITHUB_RUN_ID=42",
		"HEAD_SHA="+scopeHead, "PR_NUMBER=7", "RUNNER_OS=Linux")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci_scope.py %s: %v\n%s", command, err, stderr.String())
	}
	t.Log(strings.TrimSpace(stderr.String()))
	return strings.TrimSpace(string(out)), posted
}

func goCacheKey(t *testing.T, scope string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(repoRoot(), ".github", "scripts", "go-cache-key.sh"), scope) //nolint:gosec // a fixed script of this repository
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "RUNNER_OS=Linux")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go-cache-key.sh %s: %v", scope, err)
	}
	return strings.TrimSpace(string(out))
}

// provenAPI is a push whose tree the merged pull request's green run checked. `change` breaks it.
func provenAPI(t *testing.T, change func(api fakeAPI, status, run object)) fakeAPI {
	t.Helper()
	status := object{
		"context": "ci/proven-tree", "description": scopeTree,
		"target_url": "https://github.com/" + scopeRepo + "/actions/runs/42",
		"creator":    object{"login": "github-actions[bot]"},
	}
	run := object{
		"path": ".github/workflows/ci.yml", "event": "pull_request", "status": "completed",
		"conclusion": "success", "head_sha": scopeHead, "head_repository": object{"full_name": scopeRepo},
	}
	base := "repos/" + scopeRepo
	api := fakeAPI{
		base + "/git/commits/" + scopeMerge: object{
			"tree":    object{"sha": scopeTree},
			"parents": []object{{"sha": strings.Repeat("0", 40)}, {"sha": scopeHead}},
		},
		base + "/commits/" + scopeHead + "/statuses?per_page=100": []object{status},
		base + "/actions/runs/42":                                 run,
	}
	for _, scope := range []string{"build", "ops", "infra"} {
		key := goCacheKey(t, scope)
		api[base+"/actions/caches?ref=refs/heads/develop&key="+key] = object{"actions_caches": []object{{"key": key}}}
	}
	if change != nil {
		change(api, status, run)
	}
	return api
}

func TestProvenTreeNeedsAGreenRunOfTheSameTree(t *testing.T) {
	if got, _ := provenAPI(t, nil).run(t, "proven-tree"); got != "true" {
		t.Fatalf("a tree its pull request proved: got %s, want true", got)
	}
	base := "repos/" + scopeRepo
	for name, change := range map[string]func(api fakeAPI, status, run object){
		"the run checked another tree":  func(_ fakeAPI, status, _ object) { status["description"] = strings.Repeat("4", 40) },
		"someone else wrote the status": func(_ fakeAPI, status, _ object) { status["creator"] = object{"login": "someone"} },
		"the status is another check's": func(_ fakeAPI, status, _ object) { status["context"] = "staging/deploy" },
		"the run failed":                func(_ fakeAPI, _, run object) { run["conclusion"] = "failure" },
		"the run has not finished":      func(_ fakeAPI, _, run object) { run["status"], run["conclusion"] = "in_progress", nil },
		"the run is another workflow's": func(_ fakeAPI, _, run object) { run["path"] = ".github/workflows/other.yml" },
		"the run is of another event":   func(_ fakeAPI, _, run object) { run["event"] = "workflow_dispatch" },
		"the run is of another commit":  func(_ fakeAPI, _, run object) { run["head_sha"] = strings.Repeat("5", 40) },
		"the run came from a fork":      func(_ fakeAPI, _, run object) { run["head_repository"] = object{"full_name": "fork/loop-runtime"} },
		"the commit is not a merge": func(api fakeAPI, _, _ object) {
			api[base+"/git/commits/"+scopeMerge].(object)["parents"] = []object{{"sha": scopeHead}}
		},
		"the statuses cannot be read": func(api fakeAPI, _, _ object) { delete(api, base+"/commits/"+scopeHead+"/statuses?per_page=100") },
		"the run cannot be read":      func(api fakeAPI, _, _ object) { delete(api, base+"/actions/runs/42") },
		"develop lost the Go cache a shard saves": func(api fakeAPI, _, _ object) {
			api[base+"/actions/caches?ref=refs/heads/develop&key="+goCacheKey(t, "ops")] = object{"actions_caches": []object{}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, _ := provenAPI(t, change).run(t, "proven-tree"); got != "false" {
				t.Errorf("got %s, want false: develop would skip tests nobody ran", got)
			}
		})
	}
}

// What record-tree writes is what proven-tree accepts.
func TestTheRecordedTreeIsTheOneDevelopAccepts(t *testing.T) {
	base := "repos/" + scopeRepo
	_, posted := provenAPI(t, nil).run(t, "record-tree")
	proof, ok := posted[base+"/statuses/"+scopeHead]
	if !ok {
		t.Fatalf("no status written on the head of the pull request: %v", posted)
	}
	proof["creator"] = object{"login": "github-actions[bot]"}
	api := provenAPI(t, func(api fakeAPI, _, _ object) {
		api[base+"/commits/"+scopeHead+"/statuses?per_page=100"] = []object{proof}
	})
	if got, _ := api.run(t, "proven-tree"); got != "true" {
		t.Errorf("develop refused the proof %v", proof)
	}
}

func TestDocsOnlyMeansEveryFileIsMarkdown(t *testing.T) {
	files := func(entries ...object) fakeAPI {
		return fakeAPI{"repos/" + scopeRepo + "/pulls/7/files?per_page=100": entries}
	}
	tooMany := make([]object, 3000)
	for i := range tooMany {
		tooMany[i] = object{"filename": "docs/a.md"}
	}
	for name, tc := range map[string]struct {
		api  fakeAPI
		want string
	}{
		"only Markdown":            {files(object{"filename": "README.md"}, object{"filename": "api/NOTES.md"}), "true"},
		"one file of code":         {files(object{"filename": "README.md"}, object{"filename": "api/main.go"}), "false"},
		"code renamed to Markdown": {files(object{"filename": "api/main.md", "previous_filename": "api/main.go"}), "false"},
		"code on the second page": {fakeAPI{"repos/" + scopeRepo + "/pulls/7/files?per_page=100": pages{
			{{"filename": "README.md"}}, {{"filename": "api/main.go"}},
		}}, "false"},
		"a list GitHub may have cut":    {files(tooMany...), "false"},
		"no file":                       {files(), "false"},
		"a list that could not be read": {fakeAPI{}, "false"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, _ := tc.api.run(t, "docs-only"); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAPushIsCoveredOnlyByAPullRequestRunThatExists(t *testing.T) {
	base := "repos/" + scopeRepo
	pulls := func(state, head, into string) []object {
		return []object{{"number": 7, "state": state, "head": object{"sha": head}, "base": object{"ref": into}}}
	}
	runs := object{"workflow_runs": []object{{"html_url": "https://github.com/run"}}}
	for name, tc := range map[string]struct {
		pulls any
		runs  any
		want  string
	}{
		"open pull request with a run": {pulls("open", scopeMerge, "develop"), runs, "true"},
		"no pull request":              {[]object{}, runs, "false"},
		"closed pull request":          {pulls("closed", scopeMerge, "develop"), runs, "false"},
		"the pull request moved on":    {pulls("open", scopeHead, "develop"), runs, "false"},
		"stacked on another branch":    {pulls("open", scopeMerge, "feature"), runs, "false"},
		"the runs cannot be read":      {pulls("open", scopeMerge, "develop"), nil, "false"},
	} {
		t.Run(name, func(t *testing.T) {
			api := fakeAPI{base + "/commits/" + scopeMerge + "/pulls": tc.pulls}
			if tc.runs != nil {
				api[base+"/actions/workflows/ci.yml/runs?event=pull_request&head_sha="+scopeMerge] = tc.runs
			}
			if got, _ := api.run(t, "pr-scans"); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// `CI gate` is the one required check and a skipped job reads as a pass on GitHub, so the gate has
// to refuse every skip it was not given a reason for.
func TestCIGateAcceptsASkipOnlyWithItsReason(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(content, &workflow); err != nil {
		t.Fatal(err)
	}
	gate := workflow.Jobs["ci-gate"].Steps
	if len(gate) == 0 || gate[0].Run == "" {
		t.Fatal("ci.yml: the first step of ci-gate is not a script")
	}

	pullRequest := map[string]string{
		"FULL_TIER": "false", "IS_FORK": "false", "IS_PR": "true", "IS_DEVELOP_PUSH": "false",
		"CHANGES": "success", "INTEGRATION_CHANGED": "false", "DOCS_ONLY": "false", "PROVEN": "false",
		"GO": "success", "SECRETS": "success", "RACE": "skipped", "TENANT": "skipped", "PUBLIC": "success",
	}
	develop := map[string]string{
		"FULL_TIER": "true", "IS_FORK": "false", "IS_PR": "false", "IS_DEVELOP_PUSH": "true",
		"CHANGES": "success", "INTEGRATION_CHANGED": "", "DOCS_ONLY": "false", "PROVEN": "false",
		"GO": "success", "SECRETS": "success", "RACE": "success", "TENANT": "success", "PUBLIC": "success",
	}
	for name, tc := range map[string]struct {
		base   map[string]string
		change map[string]string
		green  bool
	}{
		"pull request, everything ran":                {pullRequest, nil, true},
		"pull request, Markdown only":                 {pullRequest, map[string]string{"GO": "skipped", "DOCS_ONLY": "true"}, true},
		"pull request, go skipped for no reason":      {pullRequest, map[string]string{"GO": "skipped"}, false},
		"pull request, go skipped as proven":          {pullRequest, map[string]string{"GO": "skipped", "PROVEN": "true"}, false},
		"pull request, Markdown only, scan skipped":   {pullRequest, map[string]string{"GO": "skipped", "DOCS_ONLY": "true", "SECRETS": "skipped"}, false},
		"pull request, Markdown only, scan failed":    {pullRequest, map[string]string{"GO": "skipped", "DOCS_ONLY": "true", "SECRETS": "failure"}, false},
		"pull request, Markdown only, go failed":      {pullRequest, map[string]string{"GO": "failure", "DOCS_ONLY": "true"}, false},
		"pull request, changes failed":                {pullRequest, map[string]string{"CHANGES": "failure"}, false},
		"fork pull request":                           {pullRequest, map[string]string{"IS_FORK": "true", "GO": "skipped", "SECRETS": "skipped"}, true},
		"develop, everything ran":                     {develop, nil, true},
		"develop, proven tree":                        {develop, map[string]string{"GO": "skipped", "SECRETS": "skipped", "PROVEN": "true"}, true},
		"develop, skipped without proof":              {develop, map[string]string{"GO": "skipped", "SECRETS": "skipped"}, false},
		"develop, proven tree, race failed":           {develop, map[string]string{"GO": "skipped", "SECRETS": "skipped", "PROVEN": "true", "RACE": "failure"}, false},
		"develop, proven tree, integration skipped":   {develop, map[string]string{"GO": "skipped", "SECRETS": "skipped", "PROVEN": "true", "TENANT": "skipped"}, false},
		"main or a manual run, skipped though proven": {develop, map[string]string{"IS_DEVELOP_PUSH": "false", "CHANGES": "skipped", "GO": "skipped", "PROVEN": "true"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", gate[0].Run) //nolint:gosec // the gate script of this repository
			cmd.Env = os.Environ()
			for key, value := range tc.base {
				if changed, ok := tc.change[key]; ok {
					value = changed
				}
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			out, err := cmd.CombinedOutput()
			if green := err == nil; green != tc.green {
				t.Errorf("gate green = %v, want %v\n%s", green, tc.green, out)
			}
		})
	}
}
