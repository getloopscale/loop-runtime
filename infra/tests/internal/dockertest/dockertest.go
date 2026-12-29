// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package dockertest declares the infra/tests tests that need a Docker daemon. Such a test calls
// Require(t) in its own body, where Declared finds it for infra/tools/heavy-gate/gate-job.sh: the
// gate runs those tests in a job that has a daemon (HEAVY_RUN_DOCKER=1 on an EC2 runner) and the
// others where there is none. Check fails a package in which a test reaches the docker binary
// without that declaration, so a new one cannot land in the job without a daemon unnoticed.
package dockertest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Marker is the call Check and Declared look for in a test's body.
const Marker = "dockertest.Require(t)"

// Require fails the test when no Docker daemon answers and CI is set, as CI must run it; outside
// CI it skips, so a workstation without Docker still runs the rest of the package.
func Require(t testing.TB) {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("docker does not answer, and CI must run this test: %v", err)
		}
		t.Skip("docker does not answer (https://github.com/getloopscale/loop-runtime/issues/68)")
	}
}

// Check parses the Go files of the package in dir and fails t for every top-level test that
// reaches the docker binary, through the functions of the package it calls, without calling
// Require in its own body, and for every test that calls Require and never reaches docker.
func Check(t *testing.T, dir string) {
	t.Helper()
	problems, err := Problems(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// Problems is Check's findings for the package in dir.
func Problems(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	bodies := map[string][]*ast.BlockStmt{} // a function's name, and a method's, to its bodies
	var tests []*ast.FuncDecl
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			bodies[fn.Name.Name] = append(bodies[fn.Name.Name], fn.Body)
			if fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && strings.HasSuffix(fset.File(fn.Pos()).Name(), "_test.go") {
				tests = append(tests, fn)
			}
		}
	}
	// A function reaches docker when its body runs the docker binary or calls, by name, a
	// function or method of the package that does. Methods are matched by name alone, which
	// can only add a test to those that must declare it.
	reaches := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, list := range bodies {
			if reaches[name] {
				continue
			}
			for _, body := range list {
				if runsDocker(body, reaches) {
					reaches[name], changed = true, true
					break
				}
			}
		}
	}
	var problems []string
	for _, fn := range tests {
		declared := callsRequire(fn.Body)
		reached := runsDocker(fn.Body, reaches)
		where := fset.Position(fn.Pos())
		switch {
		case reached && !declared:
			problems = append(problems, fmt.Sprintf("%s:%d: %s runs docker and does not call %s in its body", filepath.Base(where.Filename), where.Line, fn.Name.Name, Marker))
		case declared && !reached:
			problems = append(problems, fmt.Sprintf("%s:%d: %s calls %s and never runs docker", filepath.Base(where.Filename), where.Line, fn.Name.Name, Marker))
		}
	}
	slices.Sort(problems)
	return problems, nil
}

// Declared is the tests of the package in dir that call Require(t) in their own body, sorted:
// the tests gate-job.sh runs in the job with a Docker daemon and leaves out of the others
// (go run ./internal/dockertest/list <dir>).
func Declared(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	var names []string
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Body != nil && strings.HasPrefix(fn.Name.Name, "Test") && callsRequire(fn.Body) {
				names = append(names, fn.Name.Name)
			}
		}
	}
	slices.Sort(names)
	return names, nil
}

// runsDocker says whether body calls exec.Command, exec.CommandContext or exec.LookPath with
// the literal "docker", or a function reaches names. Require does not count: a test that calls it
// and runs nothing else of docker declares a daemon it does not use.
func runsDocker(body *ast.BlockStmt, reaches map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			found = reaches[fun.Name]
		case *ast.SelectorExpr:
			pkg, _ := fun.X.(*ast.Ident)
			switch {
			case pkg != nil && pkg.Name == "exec" && (fun.Sel.Name == "Command" || fun.Sel.Name == "LookPath"):
				found = len(call.Args) > 0 && isDocker(call.Args[0])
			case pkg != nil && pkg.Name == "exec" && fun.Sel.Name == "CommandContext":
				found = len(call.Args) > 1 && isDocker(call.Args[1])
			default:
				found = reaches[fun.Sel.Name]
			}
		}
		return !found
	})
	return found
}

func isDocker(arg ast.Expr) bool {
	lit, ok := arg.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	s, err := strconv.Unquote(lit.Value)
	return err == nil && s == "docker"
}

// callsRequire says whether body itself calls dockertest.Require(t).
func callsRequire(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "dockertest" && sel.Sel.Name == "Require" {
					if len(call.Args) == 1 {
						if arg, ok := call.Args[0].(*ast.Ident); ok && arg.Name == "t" {
							found = true
						}
					}
				}
			}
		}
		return !found
	})
	return found
}
