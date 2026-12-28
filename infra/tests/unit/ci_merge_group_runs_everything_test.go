// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"
)

// The pull request tier of ci.yml runs a subset; the merge queue is where a change is proven, so
// on a merge group every job runs, and the only jobs it skips are the pull request's own
// stand-ins, each named below with the job of the full tier that covers it. The test evaluates
// each job's `if` the way Actions does, with the results of the jobs it needs, on a merge group
// whose inputs prior-verdict did not find verified, and on the jobs of the workflows ci.yml calls.

// Jobs that exist only for a pull request, and what covers them on a merge group.
var pullRequestOnlyJobs = map[string]string{
	"changes":             "a merge group runs every job, so there is no area to classify",
	"preprod-pins":        "the pins it checks are checked again by preprod-images.yml when they deploy",
	"emulator-pins":       "the pull request that changes the taskfile ran it; the merge group's merge commit changes no pin of its own",
	"changelog-fragments": "the fragment is the pull request's own; the merge group's merge commit has none of its own",
	"operators":           "operator-admission runs every package of the operators module",
}

func TestMergeGroupRunsEveryJob(t *testing.T) {
	ran := simulateWorkflow(t, "ci.yml", mergeGroupContext(), map[string]map[string]any{
		"prior-verdict": {"tree": "run", "formal": "run"},
	})
	var skipped []string
	for name, result := range ran {
		if result != "success" {
			skipped = append(skipped, name)
		}
	}
	sort.Strings(skipped)
	var want []string
	for name := range pullRequestOnlyJobs {
		want = append(want, name)
	}
	sort.Strings(want)
	if !slices.Equal(skipped, want) {
		t.Errorf("on a merge group these jobs do not run: %v; only the pull request's own stand-ins may skip there: %v", skipped, want)
	}
}

// The jobs of the workflows ci.yml calls run on a merge group too.
func TestMergeGroupRunsEveryJobOfTheCalledWorkflows(t *testing.T) {
	var called int
	for name, job := range ciJobs(t, "ci.yml") {
		if !strings.HasPrefix(job.Uses, "./.github/workflows/") {
			continue
		}
		called++
		workflow := filepath.Base(job.Uses)
		for inner, result := range simulateWorkflow(t, workflow, mergeGroupContext(), nil) {
			if result != "success" {
				t.Errorf("%s (called by ci.yml job %s): job %s does not run on a merge group", workflow, name, inner)
			}
		}
	}
	if called == 0 {
		t.Error("ci.yml calls no workflow: this test checked nothing")
	}
}

// The context of a merge group: no pull request, no base_ref.
func mergeGroupContext() map[string]any {
	return map[string]any{
		"github.event_name": "merge_group",
		"github.repository": "getloopscale/loop-runtime",
		"github.ref":        "refs/heads/gh-readonly-queue/develop/pr-1-0000000000000000000000000000000000000000",
	}
}

// simulateWorkflow returns the result of each job of the workflow: success when its condition
// holds, skipped otherwise. outputs gives the outputs of the jobs that have some.
func simulateWorkflow(t *testing.T, workflow string, context map[string]any, outputs map[string]map[string]any) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", workflow)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Needs any    `yaml:"needs"`
			If    string `yaml:"if"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("%s: %v", workflow, err)
	}
	results := map[string]string{}
	var resolve func(name string, depth int) string
	resolve = func(name string, depth int) string {
		if r, ok := results[name]; ok {
			return r
		}
		job, ok := wf.Jobs[name]
		if !ok || depth > len(wf.Jobs) {
			t.Fatalf("%s: job %q is not defined or its needs form a cycle", workflow, name)
		}
		vars := map[string]any{}
		for k, v := range context {
			vars[k] = v
		}
		needsSucceeded := true
		for _, need := range toStrings(job.Needs) {
			r := resolve(need, depth+1)
			vars["needs."+need+".result"] = r
			for k, v := range outputs[need] {
				vars["needs."+need+".outputs."+k] = v
			}
			needsSucceeded = needsSucceeded && r == "success"
		}
		cond := strings.TrimSpace(job.If)
		cond = strings.TrimSuffix(strings.TrimPrefix(cond, "${{"), "}}")
		run := needsSucceeded
		if cond != "" {
			e := &ghExpr{src: cond, vars: vars, needsSucceeded: needsSucceeded}
			v := e.parse()
			if e.err != nil {
				t.Fatalf("%s: job %s: if %q: %v", workflow, name, job.If, e.err)
			}
			run = ghTruthy(v)
			if !e.statusFunction {
				run = run && needsSucceeded
			}
		}
		results[name] = map[bool]string{true: "success", false: "skipped"}[run]
		return results[name]
	}
	for name := range wf.Jobs {
		resolve(name, 0)
	}
	return results
}

// ghExpr evaluates the subset of the Actions expression language the job conditions use:
// literals, context properties, !, ==, !=, &&, ||, parentheses and the status functions.
type ghExpr struct {
	src            string
	pos            int
	vars           map[string]any
	needsSucceeded bool
	statusFunction bool
	err            error
}

func (e *ghExpr) parse() any {
	v := e.or()
	e.space()
	if e.err == nil && e.pos != len(e.src) {
		e.err = fmt.Errorf("unexpected %q at %d", e.src[e.pos:], e.pos)
	}
	return v
}

func (e *ghExpr) space() {
	for e.pos < len(e.src) && unicode.IsSpace(rune(e.src[e.pos])) {
		e.pos++
	}
}

func (e *ghExpr) eat(tok string) bool {
	e.space()
	if strings.HasPrefix(e.src[e.pos:], tok) {
		e.pos += len(tok)
		return true
	}
	return false
}

// Like Actions, && and || return one of their operands.
func (e *ghExpr) or() any {
	v := e.and()
	for e.err == nil && e.eat("||") {
		r := e.and()
		if !ghTruthy(v) {
			v = r
		}
	}
	return v
}

func (e *ghExpr) and() any {
	v := e.cmp()
	for e.err == nil && e.eat("&&") {
		r := e.cmp()
		if ghTruthy(v) {
			v = r
		}
	}
	return v
}

func (e *ghExpr) cmp() any {
	v := e.unary()
	for e.err == nil {
		switch {
		case e.eat("=="):
			v = ghEqual(v, e.unary())
		case e.eat("!="):
			v = !ghEqual(v, e.unary())
		default:
			return v
		}
	}
	return v
}

func (e *ghExpr) unary() any {
	if e.eat("!") {
		return !ghTruthy(e.unary())
	}
	return e.primary()
}

func (e *ghExpr) primary() any {
	e.space()
	if e.pos >= len(e.src) {
		e.err = fmt.Errorf("unexpected end")
		return nil
	}
	switch c := e.src[e.pos]; {
	case c == '(':
		e.pos++
		v := e.or()
		if !e.eat(")") && e.err == nil {
			e.err = fmt.Errorf("missing ) at %d", e.pos)
		}
		return v
	case c == '\'':
		end := strings.IndexByte(e.src[e.pos+1:], '\'')
		if end < 0 {
			e.err = fmt.Errorf("unterminated string at %d", e.pos)
			return nil
		}
		v := e.src[e.pos+1 : e.pos+1+end]
		e.pos += end + 2
		return v
	default:
		start := e.pos
		for e.pos < len(e.src) && (unicode.IsLetter(rune(e.src[e.pos])) || unicode.IsDigit(rune(e.src[e.pos])) || strings.ContainsRune("._-", rune(e.src[e.pos]))) {
			e.pos++
		}
		name := e.src[start:e.pos]
		if name == "" {
			e.err = fmt.Errorf("unexpected %q at %d", e.src[e.pos:], e.pos)
			return nil
		}
		if e.eat("(") {
			if !e.eat(")") {
				e.err = fmt.Errorf("function %s takes no argument here", name)
				return nil
			}
			e.statusFunction = true
			switch name {
			case "always":
				return true
			case "cancelled":
				return false
			case "success":
				return e.needsSucceeded
			case "failure":
				return false
			}
			e.err = fmt.Errorf("unknown function %s", name)
			return nil
		}
		switch name {
		case "true":
			return true
		case "false":
			return false
		case "null":
			return nil
		}
		return e.vars[name]
	}
}

func ghTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	}
	return true
}

// Actions compares strings without case; null equals only null.
func ghEqual(a, b any) bool {
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.EqualFold(as, bs)
	}
	return a == b
}

// The evaluator itself, on the cases the job conditions depend on.
func TestGitHubExpressionSubset(t *testing.T) {
	vars := map[string]any{"github.event_name": "merge_group", "needs.a.outputs.tree": "run"}
	for _, c := range []struct {
		expr string
		want bool
	}{
		{"github.event_name != 'pull_request'", true},
		{"github.event.pull_request.draft != true", true},
		{"github.event.pull_request.draft != true && (github.event_name == 'pull_request')", false},
		{"always() && needs.a.outputs.tree != 'reused'", true},
		{"!cancelled() && (github.event_name == 'push' || github.event_name == 'merge_group')", true},
		{"github.base_ref == 'main'", false},
		{"!(github.event_name == 'merge_group')", false},
		{"github.event_name == 'MERGE_GROUP'", true},
	} {
		e := &ghExpr{src: c.expr, vars: vars, needsSucceeded: true}
		if got := ghTruthy(e.parse()); e.err != nil || got != c.want {
			t.Errorf("%s = %v (%v), want %v", c.expr, got, e.err, c.want)
		}
	}
}
