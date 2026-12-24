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
	"strings"
	"testing"
)

// substitute is the stand-in of releaseapply's Effects that the release sequence tests drive
// while no code implements Effects.
const substitute = "../kindtest/release_sequence_driver_test.go"

// effectsImplementations returns what in the operator module's code, outside tests, looks like
// an implementation of releaseapply.Effects: a method Apply of two parameters and two results,
// the second an error, whatever the types are named or aliased, or a declaration of a value of
// type Effects. It reads the source, not the types, so it errs towards finding one.
func effectsImplementations(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Recv != nil && decl.Name.Name == "Apply" && decl.Type.Params.NumFields() == 2 && returnsResultAndError(decl.Type.Results) {
					found = append(found, fset.Position(decl.Pos()).String())
				}
			case *ast.GenDecl:
				// var _ releaseapply.Effects = ..., the usual proof that a type implements it.
				for _, spec := range decl.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok && vs.Type != nil && typeName(vs.Type) == "Effects" {
						found = append(found, fset.Position(vs.Pos()).String())
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The stand-in goes with the change that brings the real Effects: from then on the release
// sequence tests must drive releaseapply.Reconciler, and the stand-in would let them pass on
// code production never runs.
func TestPrimitiveDriverLeavesWithTheRealEffects(t *testing.T) {
	impls := effectsImplementations(t, "../..")
	if _, err := os.Stat(substitute); err == nil && len(impls) > 0 {
		t.Fatalf("releaseapply.Effects is implemented at %v, and the stand-in %s is still there: "+
			"run the release sequence tests against releaseapply.Reconciler with the real Effects, and remove primitiveSequenceDriver", impls, substitute)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// returnsResultAndError reports whether results are two, the second an error: the shape of
// (reconcile.Result, error) under any alias of the first.
func returnsResultAndError(results *ast.FieldList) bool {
	if results.NumFields() != 2 {
		return false
	}
	var types []ast.Expr
	for _, f := range results.List {
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for range n {
			types = append(types, f.Type)
		}
	}
	// The first result's name is left alone: an alias of reconcile.Result may be named anything.
	return typeName(types[1]) == "error"
}

// typeName is the name of a type expression without its package.
func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// The search finds an implementation of Effects, so the check above can fail.
func TestEffectsImplementationsAreFound(t *testing.T) {
	dir := t.TempDir()
	src := "package effects\n\nimport (\n\t\"context\"\n\n\tloopruntimev1 \"x/api/v1\"\n\t\"sigs.k8s.io/controller-runtime/pkg/reconcile\"\n)\n\n" +
		"type real struct{}\n\nfunc (real) Apply(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {\n\treturn reconcile.Result{}, nil\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "effects.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "effects_test.go"), []byte(strings.Replace(src, "real", "fake", 2)), 0o600); err != nil {
		t.Fatal(err)
	}
	aliased := "package effects\n\nimport \"context\"\n\ntype Release = struct{}\n\ntype ApplyResult struct{}\n\ntype aliased struct{}\n\n" +
		"func (aliased) Apply(context.Context, *Release) (ApplyResult, error) { return ApplyResult{}, nil }\n"
	if err := os.MkdirAll(filepath.Join(dir, "cmd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "aliased.go"), []byte(aliased), 0o600); err != nil {
		t.Fatal(err)
	}
	got := effectsImplementations(t, dir)
	if len(got) != 2 || !strings.Contains(strings.Join(got, " "), "effects.go") || !strings.Contains(strings.Join(got, " "), "aliased.go") {
		t.Fatalf("found %v, want the method of effects.go and the aliased one of cmd/aliased.go", got)
	}
}
