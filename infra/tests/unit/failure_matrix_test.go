// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The failure matrix of the cell operator lives in infra/tests/failure-matrix.yaml. Every row
// names, for each phase that owns it, the environments its proof needs and either the tests that
// give that proof or the open issue that owes them. These tests keep that file honest: every
// test it names exists where it says, runs in the environment it claims, and every proof still
// owed points at an open issue. Phase 10 runs them with LOOP_RUNTIME_PROOF=complete, and then a
// single owed proof fails the run.

const (
	failureMatrixPath = "infra/tests/failure-matrix.yaml"
	matrixRepository  = "getloopscale/loop-runtime"
	// proofModeEnv set to proofModeComplete makes an owed proof a failure.
	proofModeEnv      = "LOOP_RUNTIME_PROOF"
	proofModeComplete = "complete"
)

type failureMatrix struct {
	Rows []failureRow `yaml:"rows"`
}

type failureRow struct {
	ID      string         `yaml:"id"`
	Failure string         `yaml:"failure"`
	Result  string         `yaml:"result"`
	Proofs  []failureProof `yaml:"proofs"`
}

type failureProof struct {
	Phase        string        `yaml:"phase"`
	Environments []string      `yaml:"environments"`
	Tests        []failureTest `yaml:"tests"`
	// Pending is the open issue that owes the proof, 0 when the proof has its tests.
	Pending int `yaml:"pending"`
}

type failureTest struct {
	Module string `yaml:"module"`
	File   string `yaml:"file"`
	Name   string `yaml:"name"`
}

// The phases of the plan that own a row, and the environments a proof may require.
var (
	matrixPhases       = []string{"2", "3", "4", "5", "6", "6.1", "7", "8", "9", "10"}
	matrixEnvironments = []string{
		"admission-webhook", "argo-analysis", "build-pipeline", "clean-install", "consumers",
		"deletion-evidence", "envtest", "hpa", "keda", "kind", "kwok", "loop-edge",
		"measured-traffic", "object-store", "postgres", "preprod", "reinstalled-cell",
		"restored-postgres", "traefik", "traefik-replicas", "two-cells",
	}
	matrixModules = []string{"api", "operators", "pkg", "cmd/loop-runtime-ops", "infra/tests"}
	// The build tag a test file must carry to run in an environment: the kind job builds with
	// kind, and the journeys on preprod with live.
	environmentTags = map[string]string{"kind": "kind", "preprod": "live"}
	matrixRowID     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	goTestName      = regexp.MustCompile(`^Test([^a-z].*)?$`)
)

func readFailureMatrix(t *testing.T) failureMatrix {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), failureMatrixPath))
	if err != nil {
		t.Fatalf("read the failure matrix: %v", err)
	}
	var m failureMatrix
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", failureMatrixPath, err)
	}
	return m
}

// failureMatrixProblems is every way m breaks its contract, with root the repository the tests
// it names are looked up in.
func failureMatrixProblems(m failureMatrix, root string) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if len(m.Rows) == 0 {
		add("the matrix has no row")
	}
	seen := map[string]bool{}
	for _, row := range m.Rows {
		switch {
		case !matrixRowID.MatchString(row.ID):
			add("row %q: the id is not lower case words joined by hyphens", row.ID)
		case seen[row.ID]:
			add("row %s: the id is used twice", row.ID)
		}
		seen[row.ID] = true
		if strings.TrimSpace(row.Failure) == "" || strings.TrimSpace(row.Result) == "" {
			add("row %s: the failure and its required result must both be written", row.ID)
		}
		phases := map[string]bool{}
		for _, proof := range row.Proofs {
			where := fmt.Sprintf("row %s, phase %s", row.ID, proof.Phase)
			if !slices.Contains(matrixPhases, proof.Phase) {
				add("%s: the phase is not one of %v", where, matrixPhases)
			}
			if phases[proof.Phase] {
				add("%s: the phase has two proofs", where)
			}
			phases[proof.Phase] = true
			if len(proof.Environments) == 0 {
				add("%s: the proof names no environment", where)
			}
			for _, env := range proof.Environments {
				if !slices.Contains(matrixEnvironments, env) {
					add("%s: the environment %q is not one of %v", where, env, matrixEnvironments)
				}
			}
			switch {
			case len(proof.Tests) == 0 && proof.Pending <= 0:
				add("%s: the proof names no test and no issue that owes it", where)
			case len(proof.Tests) > 0 && proof.Pending != 0:
				add("%s: the proof names its tests and is still pending on #%d", where, proof.Pending)
			}
			for _, test := range proof.Tests {
				if problem := testProblem(root, proof, test); problem != "" {
					add("%s: %s", where, problem)
				}
			}
		}
		if !slices.ContainsFunc(row.Proofs, func(p failureProof) bool {
			return p.Phase == "10" && slices.Contains(p.Environments, "preprod")
		}) {
			add("row %s: phase 10 repeats every row on preprod, and this row has no such proof", row.ID)
		}
		if len(row.Proofs) < 2 {
			add("row %s: besides phase 10 the row needs the proof of the phase that owns it", row.ID)
		}
	}
	return problems
}

// testProblem says why test does not prove anything in proof's environments, or "".
func testProblem(root string, proof failureProof, test failureTest) string {
	if !slices.Contains(matrixModules, test.Module) {
		return fmt.Sprintf("%s: the module %q is not one of %v", test.Name, test.Module, matrixModules)
	}
	if !strings.HasPrefix(test.File, test.Module+"/") || !strings.HasSuffix(test.File, "_test.go") {
		return fmt.Sprintf("%s: %s is not a _test.go file of the module %s", test.Name, test.File, test.Module)
	}
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, test.File), nil, parser.ParseComments)
	if err != nil {
		return fmt.Sprintf("%s: %v", test.Name, err)
	}
	if !hasTestFunc(file, test.Name) {
		return fmt.Sprintf("%s has no func %s(t *testing.T)", test.File, test.Name)
	}
	tags := buildTags(file)
	for env, tag := range environmentTags {
		needs, has := slices.Contains(proof.Environments, env), slices.Contains(tags, tag)
		switch {
		case needs && !has:
			return fmt.Sprintf("%s: the proof needs %s, and %s does not build with the %s tag", test.Name, env, test.File, tag)
		case has && !needs:
			return fmt.Sprintf("%s: %s builds only with the %s tag, and the proof does not name %s", test.Name, test.File, tag, env)
		}
	}
	return ""
}

// hasTestFunc says whether file declares name as a test go test runs: TestXxx(t *testing.T).
func hasTestFunc(file *ast.File, name string) bool {
	if !goTestName.MatchString(name) {
		return false
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != name || len(fn.Type.Params.List) != 1 {
			continue
		}
		star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "T" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "testing" {
				return true
			}
		}
	}
	return false
}

// buildTags is every tag the file's //go:build line names.
func buildTags(file *ast.File) []string {
	var tags []string
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, c := range group.List {
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				continue
			}
			expr.Eval(func(tag string) bool { tags = append(tags, tag); return true })
		}
	}
	return tags
}

// owedProofs lists every pending proof, one line each, sorted.
func owedProofs(m failureMatrix) []string {
	var owed []string
	for _, row := range m.Rows {
		for _, proof := range row.Proofs {
			if proof.Pending > 0 {
				owed = append(owed, fmt.Sprintf("%s: phase %s in %s, owed by #%d",
					row.ID, proof.Phase, strings.Join(proof.Environments, ", "), proof.Pending))
			}
		}
	}
	sort.Strings(owed)
	return owed
}

// issueState answers whether an issue of the repository is open, and whether it is a pull
// request, from the GitHub REST API at base.
type issueState func(ctx context.Context, number int) (open, pullRequest bool, err error)

func githubIssueState(client *http.Client, base, token string) issueState {
	return func(ctx context.Context, number int) (bool, bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/issues/%d", base, matrixRepository, number), nil)
		if err != nil {
			return false, false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, false, fmt.Errorf("read issue #%d: %w", number, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false, false, fmt.Errorf("read issue #%d: HTTP %d", number, resp.StatusCode)
		}
		var issue struct {
			State       string          `json:"state"`
			PullRequest json.RawMessage `json:"pull_request"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&issue); err != nil {
			return false, false, fmt.Errorf("decode issue #%d: %w", number, err)
		}
		return issue.State == "open", len(issue.PullRequest) > 0, nil
	}
}

// closedOwers names every issue a pending proof cites that is closed, is a pull request, or
// cannot be read.
func closedOwers(ctx context.Context, m failureMatrix, state issueState) []string {
	cited := map[int][]string{}
	for _, row := range m.Rows {
		for _, proof := range row.Proofs {
			if proof.Pending > 0 {
				cited[proof.Pending] = append(cited[proof.Pending], row.ID+" phase "+proof.Phase)
			}
		}
	}
	numbers := make([]int, 0, len(cited))
	for n := range cited {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	var problems []string
	for _, n := range numbers {
		open, pr, err := state(ctx, n)
		switch {
		case err != nil:
			problems = append(problems, err.Error())
		case pr:
			problems = append(problems, fmt.Sprintf("#%d is a pull request, not the issue that owes %s", n, strings.Join(cited[n], "; ")))
		case !open:
			problems = append(problems, fmt.Sprintf("#%d is closed and still owes %s: name the tests or an open issue", n, strings.Join(cited[n], "; ")))
		}
	}
	return problems
}

func TestFailureMatrixNamesRealTestsAndAnOwnerForEveryMissingProof(t *testing.T) {
	m := readFailureMatrix(t)
	for _, problem := range failureMatrixProblems(m, repoRoot()) {
		t.Error(problem)
	}
}

// The issues that owe a proof are read from GitHub, with GH_TOKEN or GITHUB_TOKEN when one is
// set (CI sets it). No answer is a failure: an owner that cannot be checked is not checked.
func TestFailureMatrixOwedProofsCiteOpenIssues(t *testing.T) {
	m := readFailureMatrix(t)
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	state := githubIssueState(&http.Client{Timeout: 30 * time.Second}, "https://api.github.com", token)
	for _, problem := range closedOwers(ctx, m, state) {
		t.Error(problem)
	}
}

// The backlog of the proof. Outside the proof it is logged; with LOOP_RUNTIME_PROOF=complete
// each owed proof fails the test.
func TestFailureMatrixProofBacklog(t *testing.T) {
	owed := owedProofs(readFailureMatrix(t))
	complete := os.Getenv(proofModeEnv) == proofModeComplete
	for _, line := range owed {
		if complete {
			t.Errorf("owed: %s", line)
		} else {
			t.Logf("owed: %s", line)
		}
	}
	t.Logf("%d proofs owed", len(owed))
}

// The checks above, against matrices made to break each rule.
func TestFailureMatrixChecksRefuseEveryBrokenRule(t *testing.T) {
	root := t.TempDir()
	write := func(path, body string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("operators/a/plain_test.go", "package a\n\nimport \"testing\"\n\nfunc TestPlain(t *testing.T) {}\n\nfunc helper(t *testing.T) {}\n")
	write("operators/a/kind_test.go", "//go:build kind\n\npackage a\n\nimport \"testing\"\n\nfunc TestInKind(t *testing.T) {}\n")
	write("infra/tests/b/live_test.go", "//go:build live\n\npackage b\n\nimport \"testing\"\n\nfunc TestOnPreprod(t *testing.T) {}\n")

	preprod := failureProof{Phase: "10", Environments: []string{"preprod"}, Pending: 1}
	good := failureRow{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{
		{Phase: "4", Environments: []string{"kind"}, Tests: []failureTest{{"operators", "operators/a/kind_test.go", "TestInKind"}}},
		{Phase: "5", Environments: []string{"postgres"}, Tests: []failureTest{{"operators", "operators/a/plain_test.go", "TestPlain"}}},
		{Phase: "10", Environments: []string{"preprod"}, Tests: []failureTest{{"infra/tests", "infra/tests/b/live_test.go", "TestOnPreprod"}}},
	}}
	if problems := failureMatrixProblems(failureMatrix{Rows: []failureRow{good}}, root); len(problems) != 0 {
		t.Fatalf("a matrix that keeps every rule was refused: %v", problems)
	}
	with := func(p failureProof) failureMatrix {
		return failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{p, preprod}}}}
	}
	cases := []struct {
		name   string
		matrix failureMatrix
		want   string
	}{
		{"no row", failureMatrix{}, "no row"},
		{"a missing test", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: []failureTest{{"operators", "operators/a/plain_test.go", "TestGone"}}}), "has no func TestGone"},
		{"a helper, not a test", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: []failureTest{{"operators", "operators/a/plain_test.go", "helper"}}}), "has no func helper"},
		{"a missing file", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: []failureTest{{"operators", "operators/a/gone_test.go", "TestPlain"}}}), "no such file"},
		{"kind claimed for a plain test", with(failureProof{Phase: "4", Environments: []string{"kind"}, Tests: []failureTest{{"operators", "operators/a/plain_test.go", "TestPlain"}}}), "does not build with the kind tag"},
		{"a kind test outside kind", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: []failureTest{{"operators", "operators/a/kind_test.go", "TestInKind"}}}), "builds only with the kind tag"},
		{"a file of another module", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: []failureTest{{"api", "operators/a/plain_test.go", "TestPlain"}}}), "is not a _test.go file of the module api"},
		{"no test and no owner", with(failureProof{Phase: "4", Environments: []string{"kind"}}), "no test and no issue"},
		{"tests and an owner", with(failureProof{Phase: "4", Environments: []string{"postgres"}, Pending: 7, Tests: []failureTest{{"operators", "operators/a/plain_test.go", "TestPlain"}}}), "still pending on #7"},
		{"an unknown phase", with(failureProof{Phase: "11", Environments: []string{"kind"}, Pending: 1}), "is not one of"},
		{"an unknown environment", with(failureProof{Phase: "4", Environments: []string{"laptop"}, Pending: 1}), `"laptop" is not one of`},
		{"no phase 10", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{{Phase: "4", Environments: []string{"kind"}, Pending: 1}, {Phase: "5", Environments: []string{"kind"}, Pending: 1}}}}}, "has no such proof"},
		{"only phase 10", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{preprod}}}}, "the phase that owns it"},
		{"the same phase twice", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{{Phase: "4", Environments: []string{"kind"}, Pending: 1}, {Phase: "4", Environments: []string{"kind"}, Pending: 1}, preprod}}}}, "two proofs"},
		{"the same row twice", failureMatrix{Rows: []failureRow{good, good}}, "used twice"},
		{"an id that is not a slug", failureMatrix{Rows: []failureRow{{ID: "A row", Failure: "f", Result: "r", Proofs: good.Proofs}}}, "lower case words"},
		{"no required result", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Proofs: good.Proofs}}}, "must both be written"},
	}
	for _, c := range cases {
		problems := failureMatrixProblems(c.matrix, root)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
			t.Errorf("%s: want a problem with %q, got %v", c.name, c.want, problems)
		}
	}

	owed := owedProofs(with(failureProof{Phase: "4", Environments: []string{"kind", "keda"}, Pending: 9}))
	if want := []string{"a-row: phase 10 in preprod, owed by #1", "a-row: phase 4 in kind, keda, owed by #9"}; !slices.Equal(owed, want) {
		t.Errorf("the owed proofs = %q, want %q", owed, want)
	}
}

func TestFailureMatrixOwersAreReadFromGitHub(t *testing.T) {
	answers := map[string]string{
		"/repos/" + matrixRepository + "/issues/1": `{"state":"open"}`,
		"/repos/" + matrixRepository + "/issues/2": `{"state":"closed"}`,
		"/repos/" + matrixRepository + "/issues/3": `{"state":"open","pull_request":{"url":"x"}}`,
	}
	var auth []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		body, ok := answers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	m := failureMatrix{Rows: []failureRow{{ID: "a-row", Proofs: []failureProof{
		{Phase: "3", Pending: 1}, {Phase: "4", Pending: 2}, {Phase: "5", Pending: 3}, {Phase: "10", Pending: 4},
	}}}}
	problems := closedOwers(context.Background(), m, githubIssueState(server.Client(), server.URL, "a-token"))
	want := []string{
		"#2 is closed and still owes a-row phase 4: name the tests or an open issue",
		"#3 is a pull request, not the issue that owes a-row phase 5",
		"read issue #4: HTTP 404",
	}
	if !slices.Equal(problems, want) {
		t.Errorf("the problems = %q, want %q", problems, want)
	}
	for _, a := range auth {
		if a != "Bearer a-token" {
			t.Errorf("a request was sent with Authorization %q", a)
		}
	}
}
