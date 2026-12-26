// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	// standIn takes the steps after the effects that no production code takes yet: confirm,
	// abandon, retire.
	standIn = "../kindtest/release_sequence_lifecycle_test.go"
	// sequenceOperator is the operator the release sequence tests run.
	sequenceOperator = "../kindtest/release_sequence_operator_test.go"
	// rootsPackage defines the lifecycle steps the stand-in calls.
	rootsPackage = "../roots"
)

// lifecycleSteps are the methods of roots.Store the stand-in calls in place of production
// code.
var lifecycleSteps = []string{"Confirm", "Abandon", "PlanRetire", "CommitRetire"}

// lifecycleCalls returns the calls of a method named like a lifecycle step in the operator
// module's code, outside tests and outside the roots package that defines them. It reads the
// source, not the types, so it errs towards finding one.
func lifecycleCalls(t *testing.T, root, skip string) []string {
	t.Helper()
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && skip != "" && filepath.Clean(path) == filepath.Clean(skip) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && slices.Contains(lifecycleSteps, sel.Sel.Name) {
					found = append(found, fset.Position(call.Pos()).String()+" "+sel.Sel.Name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The stand-in gives way step by step: a step production takes is the release sequence tests'
// to run through that code, and the stand-in taking it too would let the tests pass on code
// production never runs. The stand-in goes once it takes no step.
func TestLifecycleStandInLeavesWithTheRealLifecycle(t *testing.T) {
	calls := lifecycleCalls(t, "../..", rootsPackage)
	src, err := os.ReadFile(standIn)
	if os.IsNotExist(err) {
		return
	} else if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), standIn, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var taken []string
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && slices.Contains(lifecycleSteps, sel.Sel.Name) && !slices.Contains(taken, sel.Sel.Name) {
				taken = append(taken, sel.Sel.Name)
			}
		}
		return true
	})
	if len(taken) == 0 {
		t.Fatalf("the stand-in %s takes no lifecycle step: remove it", standIn)
	}
	for _, c := range calls {
		if step := c[strings.LastIndex(c, " ")+1:]; slices.Contains(taken, step) {
			t.Fatalf("production code takes the lifecycle step %s at %s, and the stand-in %s takes it too: "+
				"run the release sequence tests through that code, and remove the step from lifecycleStandIn", step, c, standIn)
		}
	}
}

// The search finds a lifecycle step called outside the roots package, so the check above can
// fail.
func TestLifecycleCallsAreFound(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	call := "package p\n\nfunc f(s interface{ Confirm() error }) error { return s.Confirm() }\n"
	write("internal/releaseapply/confirm.go", call)
	write("internal/releaseapply/confirm_test.go", call)
	write("internal/roots/lifecycle.go", call)
	got := lifecycleCalls(t, dir, filepath.Join(dir, "internal/roots"))
	if len(got) != 1 || !strings.Contains(got[0], "releaseapply/confirm.go") {
		t.Fatalf("found %v, want only the call of internal/releaseapply/confirm.go", got)
	}
}

// The release sequence tests run the production reconciler and effects, and nothing in them
// stands in for releaseapply.Effects.
func TestTheSequencesRunTheProductionEffects(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), sequenceOperator, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "releaseapply" {
				used[sel.Sel.Name] = true
			}
		}
		return true
	})
	for _, name := range []string{"Applier", "Reconciler", "New"} {
		if !used[name] {
			t.Errorf("%s does not use releaseapply.%s", sequenceOperator, name)
		}
	}
	files, err := filepath.Glob("../kindtest/*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Name.Name == "Apply" && fn.Type.Params.NumFields() == 2 && fn.Type.Results.NumFields() == 2 {
				t.Errorf("%s: a method Apply of the shape of releaseapply.Effects stands in for the production effects", fset.Position(fn.Pos()))
			}
		}
	}
}
