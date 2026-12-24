// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// typeMatrix is the source of the platform's type matrix. It lives in the api module, whose
// internal package this module cannot import, so the test reads its declarations.
const typeMatrix = "../../../api/internal/manifests/object_contract.go"

// matrixEntries returns the string fields and the identifier fields of each element of the
// slice literal var name declares in the type matrix.
func matrixEntries(t *testing.T, name string) []map[string]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), typeMatrix, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if len(vs.Names) != 1 || vs.Names[0].Name != name || len(vs.Values) != 1 {
				continue
			}
			lit, ok := vs.Values[0].(*ast.CompositeLit)
			if !ok {
				t.Fatalf("%s is not a slice literal", name)
			}
			for _, el := range lit.Elts {
				entry := map[string]string{}
				for _, kv := range el.(*ast.CompositeLit).Elts {
					kv := kv.(*ast.KeyValueExpr)
					key := kv.Key.(*ast.Ident).Name
					switch v := kv.Value.(type) {
					case *ast.BasicLit:
						if s, err := strconv.Unquote(v.Value); err == nil {
							entry[key] = s
						}
					case *ast.Ident:
						entry[key] = v.Name
					}
				}
				out = append(out, entry)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s declares no %s", typeMatrix, name)
	}
	return out
}

// rendererKinds are the kinds the matrix says the renderer emits and the cell operator writes,
// at the version the platform writes them.
func rendererKinds(t *testing.T) map[schema.GroupKind]string {
	t.Helper()
	versions := map[schema.GroupKind]string{}
	for _, k := range matrixEntries(t, "kindRegistry") {
		versions[schema.GroupKind{Group: k["Group"], Kind: k["Kind"]}] = k["Version"]
	}
	out := map[schema.GroupKind]string{}
	for _, c := range matrixEntries(t, "objectContracts") {
		gk := schema.GroupKind{Group: c["Group"], Kind: c["Kind"]}
		if c["Origin"] == "OriginRenderer" && c["Apply"] != "ApplyNone" {
			out[gk] = schema.GroupVersion{Group: gk.Group, Version: versions[gk]}.String()
		}
	}
	return out
}

// A generated release holds only what the renderer emits and the operator applies: a kind
// another controller writes (a ConfigMap of the environment controller) or one outside the
// matrix would test an operator that writes what production never asks it to.
func TestProducersEmitOnlyRendererKinds(t *testing.T) {
	allowed := rendererKinds(t)
	p := Params{Namespace: "ns", Image: "image"}
	for _, scale := range []Scale{ScaleFixedOne, ScaleFixedTwo, ScaleCPU, ScaleEvent} {
		for _, invalid := range []bool{false, true} {
			for _, o := range Objects(p, Component{Name: "c", Template: "a", Scale: scale, Invalid: invalid}) {
				gvk := o.GroupVersionKind()
				want, ok := allowed[gvk.GroupKind()]
				if !ok {
					t.Errorf("%s is not a kind the matrix has the renderer emit and the operator apply", gvk.GroupKind())
				} else if o.GetAPIVersion() != want {
					t.Errorf("%s is written at %s, the matrix writes it at %s", gvk.GroupKind(), o.GetAPIVersion(), want)
				}
			}
		}
	}
}

// The matrix reading finds the renderer's kinds and leaves out the platform controllers'.
func TestRendererKindsAreReadFromTheMatrix(t *testing.T) {
	kinds := rendererKinds(t)
	if kinds[schema.GroupKind{Group: "apps", Kind: "Deployment"}] != "apps/v1" {
		t.Errorf("the Deployment is missing or at the wrong version: %v", kinds)
	}
	if _, ok := kinds[schema.GroupKind{Kind: "ConfigMap"}]; ok {
		t.Errorf("the ConfigMap, which the environment controller writes, counts as the renderer's: %v", kinds)
	}
}
