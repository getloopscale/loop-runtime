// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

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
	// Label is the Ginkgo label that selects the scenario, required when Name only starts
	// a Ginkgo suite (calls RunSpecs): the suite alone proves nothing about the row.
	Label string `yaml:"label,omitempty"`
}

// failurePlan is the matrix as the operator plan (section 8) writes it, reviewed apart from the
// YAML: every row, and the phases besides 10 that owe its proof. A row or a phase that leaves
// the YAML without leaving the plan fails the check instead of shrinking the backlog.
var failurePlan = map[string][]string{
	"api-and-core-down-one-hour":              {"4"},
	"cell-api-server-throttles":               {"5"},
	"accepted-write-lost-response":            {"5"},
	"operator-crashes-after-each-write":       {"4"},
	"every-operator-replica-crash-loops":      {"4"},
	"old-leader-returns":                      {"4", "5"},
	"late-cancel-after-newer-deploy":          {"6"},
	"pause-and-resume":                        {"4", "6"},
	"scale-mode-change-interrupted":           {"3", "4"},
	"component-fails-before-promotion":        {"3", "4"},
	"stale-duplicate-or-foreign-status":       {"5"},
	"three-components-one-fails":              {"6"},
	"hpa-scales-during-server-canary":         {"3"},
	"weighted-object-deleted-during-canary":   {"3", "4"},
	"worker-keda-scales-during-server-canary": {"4"},
	"object-loses-label-or-other-owner":       {"4"},
	"delete-refused-or-finalizer-stuck":       {"4"},
	"resource-near-size-limit":                {"2", "4"},
	"operator-upgrade-during-rollout":         {"8"},
	"old-postgres-backup-restored":            {"8"},
	"cell-lost-and-rebuilt":                   {"8"},
	"build-without-git-gitea-argocd":          {"7", "9"},
	"tenant-move-interrupted":                 {"5", "6"},
	"edge-publication-partial":                {"5", "6"},
	"run-job-lost":                            {"6.1"},
	"cancel-between-run-upload-and-commit":    {"6.1"},
	"failure-before-success-event-commit":     {"6"},
	"create-held-during-deletion":             {"3", "4"},
}

// phaseOwners is the issue that owes the proofs of each phase. Phases 6 and 9 have no issue of
// their own yet, and their proofs are owed by the epic.
var phaseOwners = map[string]int{
	"2": 1066, "3": 1071, "4": 1247, "5": 1094, "6": 1062, "6.1": 1301, "7": 1072, "8": 1309, "9": 1062, "10": 1427,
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
	// kind, and the journeys on preprod with live. Every runner is linux/amd64.
	environmentTags = map[string]string{"kind": "kind", "preprod": "live"}
	matrixRowID     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

func readFailureMatrix(t *testing.T) failureMatrix {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), failureMatrixPath))
	if err != nil {
		t.Fatalf("read the failure matrix: %v", err)
	}
	m, err := decodeFailureMatrix(raw)
	if err != nil {
		t.Fatalf("%s: %v", failureMatrixPath, err)
	}
	return m
}

// decodeFailureMatrix reads a matrix with no unknown field, from a single YAML document.
func decodeFailureMatrix(raw []byte) (failureMatrix, error) {
	var m failureMatrix
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return failureMatrix{}, err
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return failureMatrix{}, fmt.Errorf("more than one YAML document (%v): the rows after the first would be ignored", err)
	}
	return m, nil
}

// failureMatrixProblems is every way m breaks its contract against plan and owners (failurePlan
// and phaseOwners), with root the repository the tests it names are looked up in.
func failureMatrixProblems(m failureMatrix, root string, plan map[string][]string, owners map[string]int) []string {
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
		want, planned := plan[row.ID]
		if !planned {
			add("row %s is not a row of the plan", row.ID)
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
			case proof.Pending > 0 && proof.Pending != owners[proof.Phase]:
				add("%s: the proof is pending on #%d, and #%d owes the proofs of phase %s", where, proof.Pending, owners[proof.Phase], proof.Phase)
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
		if planned {
			for _, phase := range want {
				if !phases[phase] {
					add("row %s: the plan has phase %s owe a proof, and the row has none for it", row.ID, phase)
				}
			}
			for phase := range phases {
				if phase != "10" && !slices.Contains(want, phase) {
					add("row %s: phase %s owes no proof of this row in the plan", row.ID, phase)
				}
			}
		}
	}
	for _, id := range sortedRowIDs(plan) {
		if !seen[id] {
			add("row %s of the plan is missing from the matrix", id)
		}
	}
	return problems
}

func sortedRowIDs(plan map[string][]string) []string {
	ids := make([]string, 0, len(plan))
	for id := range plan {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// testProblem says why test does not prove anything in proof's environments, or "".
func testProblem(root string, proof failureProof, test failureTest) string {
	if !slices.Contains(matrixModules, test.Module) {
		return fmt.Sprintf("%s: the module %q is not one of %v", test.Name, test.Module, matrixModules)
	}
	if path.Clean(test.File) != test.File || !strings.HasPrefix(test.File, test.Module+"/") || !strings.HasSuffix(test.File, "_test.go") {
		return fmt.Sprintf("%s: %s is not a clean path to a _test.go file of the module %s", test.Name, test.File, test.Module)
	}
	for _, part := range strings.Split(test.File, "/") {
		if part == "testdata" || strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".") {
			return fmt.Sprintf("%s: go test never builds %s (testdata, or a name that starts with _ or .)", test.Name, test.File)
		}
	}
	if owner := moduleOf(root, test.File); owner != test.Module {
		return fmt.Sprintf("%s: %s belongs to the module %q, not %s", test.Name, test.File, owner, test.Module)
	}
	full := filepath.Join(root, filepath.FromSlash(test.File))
	file, err := parser.ParseFile(token.NewFileSet(), full, nil, parser.ParseComments)
	if err != nil {
		return fmt.Sprintf("%s: %v", test.Name, err)
	}
	fn := testFunc(file, test.Name)
	if fn == nil {
		return fmt.Sprintf("%s has no func %s(t *testing.T) that go test runs", test.File, test.Name)
	}
	var tags []string
	for env, tag := range environmentTags {
		if slices.Contains(proof.Environments, env) {
			tags = append(tags, tag)
		}
	}
	sort.Strings(tags)
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = "linux", "amd64", true, tags
	ok, err := ctx.MatchFile(filepath.Dir(full), filepath.Base(full))
	switch {
	case err != nil:
		return fmt.Sprintf("%s: %v", test.Name, err)
	case !ok:
		return fmt.Sprintf("%s: %s does not build on linux with the tags %v the proof's environments give", test.Name, test.File, tags)
	}
	// A kind or preprod proof runs only where its tag is given: a file that also builds without
	// it is a unit test, run by the unit job and never in the cluster.
	if len(tags) > 0 {
		plain := ctx
		plain.BuildTags = nil
		if ok, _ := plain.MatchFile(filepath.Dir(full), filepath.Base(full)); ok {
			return fmt.Sprintf("%s: %s builds without the tags %v, so it runs in the unit job and not in %v", test.Name, test.File, tags, proof.Environments)
		}
	}
	if callsRunSpecs(fn) {
		if test.Label == "" {
			return fmt.Sprintf("%s only starts a Ginkgo suite: name the label of the scenario that proves the row", test.Name)
		}
		if !packageHasLabel(filepath.Dir(full), test.Label) {
			return fmt.Sprintf("%s: no spec of %s carries the label %q", test.Name, filepath.Dir(test.File), test.Label)
		}
	}
	return ""
}

// moduleOf is the module of the repository a file belongs to: the directory of its nearest
// go.mod, relative to root.
func moduleOf(root, file string) string {
	for dir := path.Dir(file); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "go.mod")); err == nil {
			return dir
		}
	}
	return ""
}

// testFunc is the declaration of name if go test runs it as a test: TestXxx with Xxx not
// starting with a lower case letter, no type parameters, one parameter of type *testing.T
// (through whatever name the file imports testing as) and no result.
func testFunc(file *ast.File, name string) *ast.FuncDecl {
	rest, ok := strings.CutPrefix(name, "Test")
	if !ok {
		return nil
	}
	if r, _ := utf8.DecodeRuneInString(rest); rest != "" && unicode.IsLower(r) {
		return nil
	}
	testing := ""
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == "testing" {
			testing = "testing"
			if imp.Name != nil {
				testing = imp.Name.Name
			}
		}
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != name || fn.Type.TypeParams != nil || fn.Type.Results != nil {
			continue
		}
		params := fn.Type.Params.List
		if len(params) != 1 || len(params[0].Names) > 1 {
			continue
		}
		star, ok := params[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "T" {
			if pkg, ok := sel.X.(*ast.Ident); ok && testing != "" && pkg.Name == testing {
				return fn
			}
		}
	}
	return nil
}

func callsRunSpecs(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			switch f := call.Fun.(type) {
			case *ast.Ident:
				found = found || f.Name == "RunSpecs"
			case *ast.SelectorExpr:
				found = found || f.Sel.Name == "RunSpecs"
			}
		}
		return !found
	})
	return found
}

// packageHasLabel says whether a Label(...) call of a Go file in dir names label.
func packageHasLabel(dir, label string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			continue
		}
		found := false
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return !found
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "Label" {
				for _, arg := range call.Args {
					if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, _ := strconv.Unquote(lit.Value); v == label {
							found = true
						}
					}
				}
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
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

// githubIssueState reads issues from the GitHub REST API at base. A throttled answer (429, or
// 403 with no requests left) and a 5xx are asked again, waiting what Retry-After or
// X-RateLimit-Reset says (at most 30 s, 2 s when they say nothing), up to three times and
// within ctx; what is still not an answer then is an error.
func githubIssueState(client *http.Client, base, token string, wait func(context.Context, time.Duration) error) issueState {
	return func(ctx context.Context, number int) (bool, bool, error) {
		var last error
		for attempt := 0; attempt < 3; attempt++ {
			open, pr, retryAfter, err := readIssue(ctx, client, base, token, number)
			if err == nil {
				return open, pr, nil
			}
			last = err
			if retryAfter < 0 {
				break
			}
			if werr := wait(ctx, retryAfter); werr != nil {
				return false, false, errors.Join(last, werr)
			}
		}
		return false, false, last
	}
}

// readIssue reads one issue. retryAfter is how long to wait before asking again, or negative
// when asking again would not help.
func readIssue(ctx context.Context, client *http.Client, base, token string, number int) (open, pr bool, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/issues/%d", base, matrixRepository, number), nil)
	if err != nil {
		return false, false, -1, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, false, 2 * time.Second, fmt.Errorf("read issue #%d: %w", number, err)
	}
	defer resp.Body.Close()
	throttled := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0")
	switch {
	case throttled:
		return false, false, retryWait(resp.Header), fmt.Errorf("read issue #%d: throttled by GitHub (HTTP %d)", number, resp.StatusCode)
	case resp.StatusCode >= 500:
		return false, false, retryWait(resp.Header), fmt.Errorf("read issue #%d: HTTP %d", number, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return false, false, -1, fmt.Errorf("read issue #%d: HTTP %d", number, resp.StatusCode)
	}
	var issue struct {
		State       string          `json:"state"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&issue); err != nil {
		return false, false, -1, fmt.Errorf("decode issue #%d: %w", number, err)
	}
	return issue.State == "open", len(issue.PullRequest) > 0, 0, nil
}

func retryWait(h http.Header) time.Duration {
	const ceiling = 30 * time.Second
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 {
		return min(time.Duration(s)*time.Second, ceiling)
	}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		return min(max(time.Until(time.Unix(reset, 0)), 0), ceiling)
	}
	return 2 * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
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
	for _, problem := range failureMatrixProblems(m, repoRoot(), failurePlan, phaseOwners) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	state := githubIssueState(&http.Client{Timeout: 20 * time.Second}, "https://api.github.com", token, sleepCtx)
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
	const head = "package a\n\nimport \"testing\"\n\n"
	write("operators/go.mod", "module example.com/operators\n")
	write("operators/api/go.mod", "module example.com/operators/api\n")
	write("api/go.mod", "module example.com/api\n")
	write("infra/tests/go.mod", "module example.com/infra/tests\n")
	write("operators/a/plain_test.go", head+"func TestPlain(t *testing.T) {}\n\nfunc helper(t *testing.T) {}\n\n"+
		"func TestReturns(t *testing.T) error { return nil }\n\nfunc TestPair(a, b *testing.T) {}\n\n"+
		"func TestGeneric[P any](t *testing.T) {}\n\nfunc Testéchec(t *testing.T) {}\n")
	write("operators/a/alias_test.go", "package a\n\nimport tt \"testing\"\n\nfunc TestAliased(t *tt.T) {}\n")
	write("operators/a/kind_test.go", "//go:build kind\n\n"+head+"func TestInKind(t *testing.T) {}\n")
	write("operators/a/notkind_test.go", "//go:build !kind\n\n"+head+"func TestNotKind(t *testing.T) {}\n")
	write("operators/a/kindwin_test.go", "//go:build kind && windows\n\n"+head+"func TestKindWindows(t *testing.T) {}\n")
	write("operators/a/proof_windows_test.go", head+"func TestOnWindows(t *testing.T) {}\n")
	write("operators/a/testdata/x_test.go", head+"func TestInTestdata(t *testing.T) {}\n")
	write("operators/api/v1/types_test.go", head+"func TestNested(t *testing.T) {}\n")
	write("api/b/b_test.go", head+"func TestInAPI(t *testing.T) {}\n")
	write("infra/tests/b/live_test.go", "//go:build live\n\n"+head+"func TestOnPreprod(t *testing.T) {}\n")
	write("infra/tests/c/suite_test.go", "//go:build live\n\npackage c\n\nimport \"testing\"\n\nfunc TestSuite(t *testing.T) { RunSpecs(t, \"c\") }\n")
	write("infra/tests/c/journey_test.go", "//go:build live\n\npackage c\n\nvar _ = Describe(\"x\", Label(\"live\", \"the-journey\"), func() {})\n")

	plan := map[string][]string{"a-row": {"4", "5"}}
	owners := map[string]int{"2": 2, "3": 3, "4": 4, "5": 5, "10": 10}
	test := func(module, file, name string) []failureTest {
		return []failureTest{{Module: module, File: file, Name: name}}
	}
	preprod := failureProof{Phase: "10", Environments: []string{"preprod"}, Pending: 10}
	good := failureRow{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{
		{Phase: "4", Environments: []string{"kind"}, Tests: test("operators", "operators/a/kind_test.go", "TestInKind")},
		{Phase: "5", Environments: []string{"postgres"}, Tests: append(test("operators", "operators/a/plain_test.go", "TestPlain"),
			failureTest{Module: "operators", File: "operators/a/alias_test.go", Name: "TestAliased"},
			failureTest{Module: "operators", File: "operators/a/notkind_test.go", Name: "TestNotKind"})},
		{Phase: "10", Environments: []string{"preprod"}, Tests: append(test("infra/tests", "infra/tests/b/live_test.go", "TestOnPreprod"),
			failureTest{Module: "infra/tests", File: "infra/tests/c/suite_test.go", Name: "TestSuite", Label: "the-journey"})},
	}}
	if problems := failureMatrixProblems(failureMatrix{Rows: []failureRow{good}}, root, plan, owners); len(problems) != 0 {
		t.Fatalf("a matrix that keeps every rule was refused: %v", problems)
	}
	// with is the good row with its phase 4 proof replaced.
	with := func(p failureProof) failureMatrix {
		row := good
		row.Proofs = []failureProof{p, good.Proofs[1], preprod}
		return failureMatrix{Rows: []failureRow{row}}
	}
	inPostgres := func(module, file, name string) failureMatrix {
		return with(failureProof{Phase: "4", Environments: []string{"postgres"}, Tests: test(module, file, name)})
	}
	inKind := func(file, name string) failureMatrix {
		return with(failureProof{Phase: "4", Environments: []string{"kind"}, Tests: test("operators", file, name)})
	}
	withoutPhase := func(phase string) failureMatrix {
		row := good
		row.Proofs = slices.DeleteFunc(slices.Clone(good.Proofs), func(p failureProof) bool { return p.Phase == phase })
		return failureMatrix{Rows: []failureRow{row}}
	}
	cases := []struct {
		name   string
		matrix failureMatrix
		want   string
	}{
		{"no row", failureMatrix{}, "missing from the matrix"},
		{"a row that is not the plan's", failureMatrix{Rows: []failureRow{good, {ID: "b-row", Failure: "f", Result: "r", Proofs: good.Proofs}}}, "b-row is not a row of the plan"},
		{"a planned phase dropped", withoutPhase("5"), "phase 5 owe a proof, and the row has none"},
		{"a phase the plan does not name", with(failureProof{Phase: "3", Environments: []string{"kind"}, Pending: 3}), "phase 3 owes no proof of this row"},
		{"a missing test", inPostgres("operators", "operators/a/plain_test.go", "TestGone"), "no func TestGone"},
		{"a helper, not a test", inPostgres("operators", "operators/a/plain_test.go", "helper"), "no func helper"},
		{"a test with a result", inPostgres("operators", "operators/a/plain_test.go", "TestReturns"), "no func TestReturns"},
		{"a test with two parameters", inPostgres("operators", "operators/a/plain_test.go", "TestPair"), "no func TestPair"},
		{"a generic test", inPostgres("operators", "operators/a/plain_test.go", "TestGeneric"), "no func TestGeneric"},
		{"a lower case letter after Test", inPostgres("operators", "operators/a/plain_test.go", "Testéchec"), "no func Testéchec"},
		{"a missing file", inPostgres("operators", "operators/a/gone_test.go", "TestPlain"), "no such file"},
		{"a path that climbs out", inPostgres("operators", "operators/../api/b/b_test.go", "TestInAPI"), "not a clean path"},
		{"a file of a nested module", inPostgres("operators", "operators/api/v1/types_test.go", "TestNested"), `belongs to the module "operators/api"`},
		{"a file under testdata", inPostgres("operators", "operators/a/testdata/x_test.go", "TestInTestdata"), "go test never builds"},
		{"a file of another module", inPostgres("api", "operators/a/plain_test.go", "TestPlain"), "not a clean path to a _test.go file of the module api"},
		{"kind claimed for a plain test", inKind("operators/a/plain_test.go", "TestPlain"), "runs in the unit job"},
		{"a test the kind tag excludes", inKind("operators/a/notkind_test.go", "TestNotKind"), "does not build on linux"},
		{"a kind test only on windows", inKind("operators/a/kindwin_test.go", "TestKindWindows"), "does not build on linux"},
		{"a file only for windows", inPostgres("operators", "operators/a/proof_windows_test.go", "TestOnWindows"), "does not build on linux"},
		{"a kind test outside kind", inPostgres("operators", "operators/a/kind_test.go", "TestInKind"), "does not build on linux with the tags []"},
		{"a suite without its label", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{good.Proofs[0], good.Proofs[1],
			{Phase: "10", Environments: []string{"preprod"}, Tests: test("infra/tests", "infra/tests/c/suite_test.go", "TestSuite")}}}}}, "only starts a Ginkgo suite"},
		{"a suite with a label no spec has", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: []failureProof{good.Proofs[0], good.Proofs[1],
			{Phase: "10", Environments: []string{"preprod"}, Tests: []failureTest{{Module: "infra/tests", File: "infra/tests/c/suite_test.go", Name: "TestSuite", Label: "another"}}}}}}}, `carries the label "another"`},
		{"no test and no owner", with(failureProof{Phase: "4", Environments: []string{"kind"}}), "no test and no issue"},
		{"tests and an owner", with(failureProof{Phase: "4", Environments: []string{"kind"}, Pending: 4, Tests: test("operators", "operators/a/kind_test.go", "TestInKind")}), "still pending on #4"},
		{"the issue of another phase", with(failureProof{Phase: "4", Environments: []string{"kind"}, Pending: 5}), "pending on #5, and #4 owes"},
		{"an unknown phase", with(failureProof{Phase: "11", Environments: []string{"kind"}, Pending: 1}), "is not one of"},
		{"an unknown environment", with(failureProof{Phase: "4", Environments: []string{"laptop"}, Pending: 4}), `"laptop" is not one of`},
		{"no phase 10", withoutPhase("10"), "has no such proof"},
		{"the same phase twice", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Result: "r", Proofs: append(slices.Clone(good.Proofs), good.Proofs[0])}}}, "two proofs"},
		{"the same row twice", failureMatrix{Rows: []failureRow{good, good}}, "used twice"},
		{"an id that is not a slug", failureMatrix{Rows: []failureRow{{ID: "A row", Failure: "f", Result: "r", Proofs: good.Proofs}}}, "lower case words"},
		{"no required result", failureMatrix{Rows: []failureRow{{ID: "a-row", Failure: "f", Proofs: good.Proofs}}}, "must both be written"},
	}
	for _, c := range cases {
		problems := failureMatrixProblems(c.matrix, root, plan, owners)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
			t.Errorf("%s: want a problem with %q, got %v", c.name, c.want, problems)
		}
	}

	owed := owedProofs(with(failureProof{Phase: "4", Environments: []string{"kind", "keda"}, Pending: 4}))
	if want := []string{"a-row: phase 10 in preprod, owed by #10", "a-row: phase 4 in kind, keda, owed by #4"}; !slices.Equal(owed, want) {
		t.Errorf("the owed proofs = %q, want %q", owed, want)
	}
}

func TestFailureMatrixDecodingRefusesAHiddenDocumentAndUnknownFields(t *testing.T) {
	if _, err := decodeFailureMatrix([]byte("rows:\n  - id: a\n---\nrows:\n  - id: b\n")); err == nil {
		t.Error("a second YAML document was accepted, and its rows would be ignored")
	}
	if _, err := decodeFailureMatrix([]byte("rows:\n  - id: a\n    pendng: 4\n")); err == nil {
		t.Error("a misspelled field was accepted")
	}
	if m, err := decodeFailureMatrix([]byte("rows:\n  - id: a\n")); err != nil || len(m.Rows) != 1 {
		t.Errorf("one document = %+v, %v", m, err)
	}
}

func TestFailureMatrixOwersAreReadFromGitHub(t *testing.T) {
	answers := map[string]string{
		"/repos/" + matrixRepository + "/issues/1": `{"state":"open"}`,
		"/repos/" + matrixRepository + "/issues/2": `{"state":"closed"}`,
		"/repos/" + matrixRepository + "/issues/3": `{"state":"open","pull_request":{"url":"x"}}`,
		"/repos/" + matrixRepository + "/issues/5": `{"state":"open"}`,
	}
	var mu sync.Mutex
	var auth []string
	throttled := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auth = append(auth, r.Header.Get("Authorization"))
		switch {
		// #5 is throttled once and then answers; #6 is always throttled; #7 always fails.
		case strings.HasSuffix(r.URL.Path, "/issues/5") && throttled["5"] == 0:
			throttled["5"]++
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		case strings.HasSuffix(r.URL.Path, "/issues/6"):
			throttled["6"]++
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			return
		case strings.HasSuffix(r.URL.Path, "/issues/7"):
			throttled["7"]++
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body, ok := answers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	var waits []time.Duration
	wait := func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	m := failureMatrix{Rows: []failureRow{{ID: "a-row", Proofs: []failureProof{
		{Phase: "3", Pending: 1}, {Phase: "4", Pending: 2}, {Phase: "5", Pending: 3}, {Phase: "10", Pending: 4},
		{Phase: "6", Pending: 5}, {Phase: "7", Pending: 6}, {Phase: "8", Pending: 7},
	}}}}
	problems := closedOwers(context.Background(), m, githubIssueState(server.Client(), server.URL, "a-token", wait))
	want := []string{
		"#2 is closed and still owes a-row phase 4: name the tests or an open issue",
		"#3 is a pull request, not the issue that owes a-row phase 5",
		"read issue #4: HTTP 404",
		"read issue #6: throttled by GitHub (HTTP 403)",
		"read issue #7: HTTP 502",
	}
	if !slices.Equal(problems, want) {
		t.Errorf("the problems = %q, want %q", problems, want)
	}
	if throttled["6"] != 3 || throttled["7"] != 3 {
		t.Errorf("a throttled or failing issue was asked %d and %d times, want 3 each", throttled["6"], throttled["7"])
	}
	if len(waits) == 0 || waits[0] != 7*time.Second {
		t.Errorf("the waits = %v, want the Retry-After of 7s first", waits)
	}
	for _, a := range auth {
		if a != "Bearer a-token" {
			t.Errorf("a request was sent with Authorization %q", a)
		}
	}
}
