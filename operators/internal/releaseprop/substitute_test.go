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

// effectsImplementations returns the methods of the operator's code, outside tests, with the
// signature of releaseapply.Effects: Apply(context.Context, *v1.EnvironmentRelease)
// (reconcile.Result, error).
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
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Apply" || fn.Type.Params.NumFields() != 2 || fn.Type.Results.NumFields() != 2 {
				continue
			}
			params := fn.Type.Params.List
			release := params[len(params)-1].Type
			star, ok := release.(*ast.StarExpr)
			if !ok {
				continue
			}
			if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "EnvironmentRelease" {
				found = append(found, fset.Position(fn.Pos()).String())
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
	impls := effectsImplementations(t, "..")
	if _, err := os.Stat(substitute); err == nil && len(impls) > 0 {
		t.Fatalf("releaseapply.Effects is implemented at %v, and the stand-in %s is still there: "+
			"run the release sequence tests against releaseapply.Reconciler with the real Effects, and remove primitiveSequenceDriver", impls, substitute)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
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
	if got := effectsImplementations(t, dir); len(got) != 1 || !strings.Contains(got[0], "effects.go") {
		t.Fatalf("found %v, want the one method of effects.go", got)
	}
}
