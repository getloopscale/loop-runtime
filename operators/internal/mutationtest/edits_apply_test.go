// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mutationtest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// mutantEdit is one edit of a mutant's table, as its source states it.
type mutantEdit struct{ file, from, to string }

// A mutant runs only in its package's CI job, some of them only on a kind cell: an edit whose
// From no longer occurs exactly once in its file, after the code it guards changed, fails
// there long after the change. Every edit of every mutant table of the operators applies to
// the code as it is, the way Run applies it: in order, each From exactly once in the file as
// the edits before it left it.
func TestEveryMutantsEditsApplyToTheCodeOnce(t *testing.T) {
	root := filepath.Join("..", "..")
	var tables []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "mutation_test.go" {
			tables = append(tables, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) == 0 {
		t.Fatal("no mutation_test.go under operators: the walk found nothing")
	}
	edits := 0
	for _, table := range tables {
		for _, mutant := range mutantEdits(t, table) {
			mutated := map[string]string{}
			for _, e := range mutant {
				edits++
				path := filepath.Join(filepath.Dir(table), e.file)
				src, ok := mutated[path]
				if !ok {
					b, err := os.ReadFile(path) //nolint:gosec // G304: a file a mutant table of this repository names
					if err != nil {
						t.Errorf("%s: an edit of %s: %v", table, e.file, err)
						break
					}
					src = string(b)
				}
				if n := strings.Count(src, e.from); n != 1 {
					t.Errorf("%s: %s holds %d copies of the guard %q, want 1", table, e.file, n, e.from)
					break
				}
				mutated[path] = strings.Replace(src, e.from, e.to, 1)
			}
		}
	}
	if edits == 0 {
		t.Fatal("no edit in the mutant tables: the parser read none")
	}
}

// mutantEdits returns, for each slice of edits in table (of mutationtest.Edit, or of a
// package's own edit type), its edits in order.
func mutantEdits(t *testing.T, table string) [][]mutantEdit {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, table, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	consts := packageConsts(t, fset, filepath.Dir(table))
	var out [][]mutantEdit
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		arr, ok := lit.Type.(*ast.ArrayType)
		if !ok || !isEditType(arr.Elt) {
			return true
		}
		var mutant []mutantEdit
		for _, elt := range lit.Elts {
			e, ok := elt.(*ast.CompositeLit)
			if !ok {
				t.Errorf("%s: an edit that is not a literal: %T", table, elt)
				continue
			}
			mutant = append(mutant, editOf(t, table, consts, e))
		}
		out = append(out, mutant)
		return false
	})
	return out
}

// isEditType reports whether expr names mutationtest.Edit or a package's own edit type.
func isEditType(expr ast.Expr) bool {
	switch x := expr.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "Edit"
	case *ast.Ident:
		return x.Name == "edit" || x.Name == "Edit"
	}
	return false
}

// editOf reads an edit literal: keyed (File, From, To) or positional (file, from, to).
func editOf(t *testing.T, table string, consts map[string]ast.Expr, lit *ast.CompositeLit) mutantEdit {
	t.Helper()
	var fields [3]string
	for i, elt := range lit.Elts {
		value, key := elt, i
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			value = kv.Value
			switch kv.Key.(*ast.Ident).Name {
			case "File", "file":
				key = 0
			case "From", "from":
				key = 1
			case "To", "to":
				key = 2
			default:
				t.Errorf("%s: an edit with the field %s", table, kv.Key.(*ast.Ident).Name)
				continue
			}
		}
		if key > 2 {
			t.Errorf("%s: an edit with more than three fields", table)
			continue
		}
		fields[key] = stringOf(t, table, consts, value)
	}
	return mutantEdit{file: fields[0], from: fields[1], to: fields[2]}
}

// packageConsts returns the values of the constants the Go files in dir declare.
func packageConsts(t *testing.T, fset *token.FileSet, dir string) map[string]ast.Expr {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]ast.Expr{}
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				v := spec.(*ast.ValueSpec)
				for i, name := range v.Names {
					if i < len(v.Values) {
						consts[name.Name] = v.Values[i]
					}
				}
			}
		}
	}
	return consts
}

// stringOf evaluates a string literal, a constant of the package, or a sum of them.
func stringOf(t *testing.T, table string, consts map[string]ast.Expr, expr ast.Expr) string {
	t.Helper()
	switch x := expr.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(x.Value)
		if err != nil {
			t.Errorf("%s: %v", table, err)
		}
		return s
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return stringOf(t, table, consts, x.X) + stringOf(t, table, consts, x.Y)
		}
	case *ast.ParenExpr:
		return stringOf(t, table, consts, x.X)
	case *ast.Ident:
		if v, ok := consts[x.Name]; ok {
			return stringOf(t, table, consts, v)
		}
	}
	t.Errorf("%s: an edit whose text is not a string literal: %T", table, expr)
	return ""
}
