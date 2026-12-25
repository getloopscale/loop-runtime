// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// chartCopyHelpers are the functions that may run helm dependency build: each builds a copy of
// a chart outside the repository, in a directory of its own (#1503). Every other caller goes
// through pkg/chartcopy.
var chartCopyHelpers = map[string]bool{
	"pkg/chartcopy/chartcopy.go:buildDependencies": true,
	// Copies every chart to a temporary directory, then checks each lock against its
	// Chart.yaml there.
	"infra/tests/charts/chart_lock_in_sync_test.go:TestEveryChartLockMatchesItsChartYAML": true,
	// Updates in place only the charts outside charts/ (infra/helm); renderablePath sends
	// the charts of charts/ to pkg/chartcopy.
	"infra/tests/helm/chartrender/helpers.go:runHelmDepUpdate": true,
}

// No Go code of the repository builds the dependencies of a chart, or installs or upgrades a
// chart, in a chart directory of the repository: helm dependency build writes into the chart it
// builds, and test processes run in parallel, so one building a chart breaks another rendering
// it (#1503). A chart is built and installed from a copy (pkg/chartcopy).
func TestNoCodeBuildsOrInstallsARepositoryChartInPlace(t *testing.T) {
	root := repoRoot()
	var violations []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			if rel == filepath.Join("infra", "tests", "unit", "testdata", "helm-chart-in-place") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || !isTestCode(filepath.ToSlash(rel)) {
			return nil
		}
		found, err := helmChartInPlace(path, filepath.ToSlash(rel), chartCopyHelpers)
		if err != nil {
			return err
		}
		violations = append(violations, found...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

// isTestCode says whether the Go file at rel is test code: a _test.go file, or a helper of the
// test modules and packages (infra/tests, operators/internal/celltest, pkg/chartcopy). A
// production tool that validates a chart on purpose, such as loop-runtime-ops chartvalidate,
// is not.
func isTestCode(rel string) bool {
	return strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "infra/tests/") ||
		strings.HasPrefix(rel, "operators/internal/celltest/") || strings.HasPrefix(rel, "pkg/chartcopy/")
}

// The check finds each way of building or installing a repository chart in place, and none in
// code that works on a copy.
func TestHelmChartInPlaceFindsTheFixtures(t *testing.T) {
	dir := filepath.Join("testdata", "helm-chart-in-place")
	bad, err := helmChartInPlace(filepath.Join(dir, "bad", "in_place.go"), "bad/in_place.go", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bad/in_place.go:13: helm dependency build outside a chart copy helper",
		"bad/in_place.go:14: helm dependency build outside a chart copy helper",
		"bad/in_place.go:20: helm install or upgrade of a chart in the repository's charts/",
		"bad/in_place.go:21: helm install or upgrade of a chart in the repository's charts/",
		"bad/in_place.go:22: helm install or upgrade of a chart in the repository's charts/",
	}
	var got []string
	for _, v := range bad {
		got = append(got, v[:strings.Index(v, ":")+strings.Index(v[strings.Index(v, ":")+1:], ":")+1]+": "+strings.SplitN(v, ": ", 2)[1])
	}
	if !slices.Equal(got, want) {
		t.Errorf("violations in the bad fixture:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	good, err := helmChartInPlace(filepath.Join(dir, "good", "copy.go"), "good/copy.go", map[string]bool{"good/copy.go:copyChart": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(good) > 0 {
		t.Errorf("violations in the good fixture: %v", good)
	}
}

// helmChartInPlace is every call in the Go file at path, named rel, that runs helm dependency
// build outside one of helpers (by "rel:function"), or helm install or upgrade with a chart
// argument that names the repository's charts/ directory. A helm call is one to a function
// named helm, or one with the literal "helm" among its arguments (exec.Command and wrappers).
func helmChartInPlace(path, rel string, helpers map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		assigned := assignments(fn.Body)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			args := flatten(call.Args)
			lits := literals(args)
			if !isHelm(call, lits) {
				return true
			}
			line := fset.Position(call.Pos()).Line
			switch {
			case slices.Contains(lits, "dependency"):
				if !helpers[rel+":"+fn.Name.Name] {
					out = append(out, rel+":"+strconv.Itoa(line)+": helm dependency build outside a chart copy helper")
				}
			case slices.Contains(lits, "install") || slices.Contains(lits, "upgrade"):
				for i, arg := range args {
					if i > 0 && isFlag(args[i-1]) {
						continue
					}
					if pointsIntoCharts(arg, assigned, 2) {
						out = append(out, rel+":"+strconv.Itoa(line)+": helm install or upgrade of a chart in the repository's charts/")
						break
					}
				}
			}
			return true
		})
	}
	return out, nil
}

func isHelm(call *ast.CallExpr, lits []string) bool {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		if fun.Name == "helm" {
			return true
		}
	case *ast.SelectorExpr:
		if fun.Sel.Name == "helm" {
			return true
		}
	}
	return slices.Contains(lits, "helm")
}

// flatten is args with the elements of []string{...} literals and the arguments of append
// calls in place, so exec.Command("helm", append([]string{"install", ...}, more...)...) reads
// as one list.
func flatten(args []ast.Expr) []ast.Expr {
	var out []ast.Expr
	for _, a := range args {
		switch e := a.(type) {
		case *ast.CompositeLit:
			out = append(out, flatten(e.Elts)...)
		case *ast.CallExpr:
			if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "append" {
				out = append(out, flatten(e.Args)...)
				continue
			}
			out = append(out, a)
		default:
			out = append(out, a)
		}
	}
	return out
}

func literals(args []ast.Expr) []string {
	var out []string
	for _, a := range args {
		if s, ok := stringLit(a); ok {
			out = append(out, s)
		}
	}
	return out
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// isFlag is a literal flag such as --values or -f: the argument after it is a file, not a chart.
func isFlag(e ast.Expr) bool {
	s, ok := stringLit(e)
	return ok && strings.HasPrefix(s, "-") && !strings.Contains(s, "=")
}

// assignments maps each name assigned in body to the expressions assigned to it.
func assignments(body *ast.BlockStmt) map[string][]ast.Expr {
	out := map[string][]ast.Expr{}
	ast.Inspect(body, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
			for i, l := range as.Lhs {
				if id, ok := l.(*ast.Ident); ok {
					out[id.Name] = append(out[id.Name], as.Rhs[i])
				}
			}
		}
		return true
	})
	return out
}

// pointsIntoCharts says whether e names a path under the repository's charts/ directory: a call
// of ChartsDir, a string with a charts/ component, a join with a "charts" element, or a name
// assigned one of them, followed depth assignments deep. A path to a .yaml file is a values
// file, not a chart.
func pointsIntoCharts(e ast.Expr, assigned map[string][]ast.Expr, depth int) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if s, ok := stringLit(x); ok && strings.HasSuffix(s, ".yaml") {
				found = false
				return false
			}
			if s, ok := stringLit(x); ok && (s == "charts" || strings.HasPrefix(s, "charts/") || strings.Contains(s, "/charts/")) {
				found = true
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "ChartsDir" {
				found = true
			}
		case *ast.Ident:
			if x.Name == "ChartsDir" {
				found = true
			}
			if depth > 0 {
				for _, rhs := range assigned[x.Name] {
					if rhs != e && pointsIntoCharts(rhs, assigned, depth-1) {
						found = true
					}
				}
			}
		}
		return true
	})
	if found {
		if call, ok := e.(*ast.CallExpr); ok {
			for _, a := range call.Args {
				if s, ok := stringLit(a); ok && strings.HasSuffix(s, ".yaml") {
					return false
				}
			}
		}
	}
	return found
}
