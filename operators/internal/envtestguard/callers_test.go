// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package envtestguard_test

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

const envtestImportPath = "sigs.k8s.io/controller-runtime/pkg/envtest"

// TestEnvtestEnvironmentsStartThroughTheGuard fails when code in this module
// calls Start on an envtest.Environment directly: that control plane would
// outlive a test binary killed by a timeout or a signal. Use
// envtestguard.Start(env) instead.
func TestEnvtestEnvironmentsStartThroughTheGuard(t *testing.T) {
	moduleRoot := filepath.Join("..", "..")
	guardDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	err = filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			abs, absErr := filepath.Abs(path)
			if absErr != nil {
				return absErr
			}
			if abs == guardDir || d.Name() == "testdata" || (strings.HasPrefix(d.Name(), ".") && path != moduleRoot) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	violations, err := directEnvtestStarts(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("envtest.Environment started without envtestguard.Start:\n  %s", strings.Join(violations, "\n  "))
	}
}

// TestDirectEnvtestStartsAreFound keeps the scan above honest: it must flag
// each shape in which this module holds an envtest.Environment, including a
// Start in a file that does not import envtest itself.
func TestDirectEnvtestStartsAreFound(t *testing.T) {
	declares := `package p

import (
	kenv "sigs.k8s.io/controller-runtime/pkg/envtest"
)

type handle struct{ TestEnv *kenv.Environment }

var shared *kenv.Environment

func a() { env := &kenv.Environment{}; env.Start() }
func b() { var env kenv.Environment; env.Start() }
func c(h *handle) { h.TestEnv.Start() }
func e(env *kenv.Environment) { env.Start() }
func fine(env *kenv.Environment, cmd interface{ Start() error }) { _ = env.Stop(); _ = cmd.Start() }
`
	uses := `package p

func d() { shared.Start() }
`
	dir := t.TempDir()
	var paths []string
	for name, src := range map[string]string{"declares.go": declares, "uses.go": uses} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	found, err := directEnvtestStarts(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 5 {
		t.Fatalf("want 5 direct starts flagged, got %d: %v", len(found), found)
	}
}

// directEnvtestStarts returns the position of every zero-argument Start call
// whose receiver is a name that any of the files declares as an
// envtest.Environment: a variable, a parameter or a struct field. Names are
// pooled across all files, since a suite declares its environment in one file
// and may use it in another, or in another package through a struct field.
func directEnvtestStarts(paths []string) ([]string, error) {
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	names := map[string]bool{}
	for _, file := range files {
		collectEnvironmentNames(file, names)
	}
	var found []string
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Start" {
				return true
			}
			var receiver string
			switch x := sel.X.(type) {
			case *ast.Ident:
				receiver = x.Name
			case *ast.SelectorExpr:
				receiver = x.Sel.Name
			}
			if names[receiver] {
				found = append(found, fset.Position(call.Pos()).String())
			}
			return true
		})
	}
	return found, nil
}

// collectEnvironmentNames adds to names every name file declares with the
// type envtest.Environment, under whatever name file imports envtest.
func collectEnvironmentNames(file *ast.File, names map[string]bool) {
	pkgName := ""
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != envtestImportPath {
			continue
		}
		pkgName = "envtest"
		if imp.Name != nil {
			pkgName = imp.Name.Name
		}
	}
	if pkgName == "" {
		return
	}
	isEnvironment := func(expr ast.Expr) bool {
		for {
			switch e := expr.(type) {
			case *ast.StarExpr:
				expr = e.X
			case *ast.UnaryExpr:
				expr = e.X
			case *ast.CompositeLit:
				expr = e.Type
			case *ast.SelectorExpr:
				x, ok := e.X.(*ast.Ident)
				return ok && x.Name == pkgName && e.Sel.Name == "Environment"
			default:
				return false
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range n.Rhs {
				if i < len(n.Lhs) && isEnvironment(rhs) {
					if id, ok := n.Lhs[i].(*ast.Ident); ok {
						names[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			if n.Type != nil && isEnvironment(n.Type) {
				for _, id := range n.Names {
					names[id.Name] = true
				}
			}
			for i, v := range n.Values {
				if i < len(n.Names) && isEnvironment(v) {
					names[n.Names[i].Name] = true
				}
			}
		case *ast.Field:
			if isEnvironment(n.Type) {
				for _, id := range n.Names {
					names[id.Name] = true
				}
			}
		}
		return true
	})
}
