// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package crdgeneration_test holds the two halves of the rule that the CRDs of
// runtime.getloopscale.com only move forward: the ratchet that makes the schema generation of
// each CRD rise with every change of its spec, and the admission policy that refuses, at the
// API server, a write that takes a CRD back to a lower generation or drops it.
package crdgeneration_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// GenerationAnnotation is the annotation the +kubebuilder:metadata marker of each type writes.
const GenerationAnnotation = "runtime.getloopscale.com/schema-generation"

// basesDir holds the CRDs controller-gen writes from operators/api.
var basesDir = filepath.Join(celltest.RepoRoot(), "operators", "config", "crd", "bases")

// generationsFile records, for each CRD, the digest of its spec at every generation: the
// i-th entry is the spec of generation i+1. Entries are only appended.
var generationsFile = filepath.Join(celltest.RepoRoot(), "operators", "config", "crd", "schema-generations.json")

// validGeneration is what the admission policy reads as a generation: a positive integer of at
// most 18 digits, without a leading zero.
var validGeneration = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// sourceCRD is one CRD of the bases directory.
type sourceCRD struct {
	name       string
	generation string
	digest     string
}

// readFile reads a file of the repository, or its mutated copy under a mutant.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	files, err := mutationtest.MutatedFiles()
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := files[path]; ok {
		path = m
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of this repository, or its mutated copy
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// specDigest is the SHA-256 of the spec in canonical JSON: keys sorted, as encoding/json
// writes a map.
func specDigest(t *testing.T, spec any) string {
	t.Helper()
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// decodeSpec reads the spec of a CRD manifest.
func decodeSpec(t *testing.T, manifest []byte) any {
	t.Helper()
	j, err := yaml.YAMLToJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// Numbers keep their literal: a float64 merges integers above 2^53.
	dec := json.NewDecoder(bytes.NewReader(j))
	dec.UseNumber()
	var obj struct {
		Spec any `json:"spec"`
	}
	if err := dec.Decode(&obj); err != nil {
		t.Fatal(err)
	}
	return obj.Spec
}

func sourceCRDs(t *testing.T) []sourceCRD {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(basesDir, "runtime.getloopscale.com_*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no CRD in %s", basesDir)
	}
	var crds []sourceCRD
	for _, p := range paths {
		var obj struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec any `json:"spec"`
		}
		if err := yaml.Unmarshal(readFile(t, p), &obj); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		crds = append(crds, sourceCRD{
			name:       obj.Metadata.Name,
			generation: obj.Metadata.Annotations[GenerationAnnotation],
			digest:     specDigest(t, decodeSpec(t, readFile(t, p))),
		})
	}
	return crds
}

// TestSpecDigestTellsLargeIntegersApart: a spec holds int64 bounds and defaults, and two
// specs that differ in one of them above 2^53 are two specs.
func TestSpecDigestTellsLargeIntegersApart(t *testing.T) {
	a := specDigest(t, decodeSpec(t, []byte("spec:\n  default: 9007199254740992\n")))
	b := specDigest(t, decodeSpec(t, []byte("spec:\n  default: 9007199254740993\n")))
	if a == b {
		t.Fatalf("two specs that differ in an integer above 2^53 have one digest, %s", a)
	}
}

// TestEveryCRDOfTheGroupDeclaresItsSchemaGeneration: the admission policy refuses a CRD of
// the group without the annotation, so a type without the marker would not install.
func TestEveryCRDOfTheGroupDeclaresItsSchemaGeneration(t *testing.T) {
	for _, crd := range sourceCRDs(t) {
		if !validGeneration.MatchString(crd.generation) {
			t.Errorf("%s: annotation %s is %q, want a positive integer: add "+
				"// +kubebuilder:metadata:annotations=%q above the type and run make manifests",
				crd.name, GenerationAnnotation, crd.generation, GenerationAnnotation+"=1")
		}
	}
}

// TestSchemaGenerationRisesWithEveryChangeOfTheSpec: the generation of a CRD is the number of
// specs it has had, and the current spec is the one recorded for it. A changed spec under the
// same generation would let the admission policy accept a rollback to the older spec.
func TestSchemaGenerationRisesWithEveryChangeOfTheSpec(t *testing.T) {
	var recorded map[string][]string
	if err := json.Unmarshal(readFile(t, generationsFile), &recorded); err != nil {
		t.Fatalf("%s: %v", generationsFile, err)
	}
	seen := map[string]bool{}
	for _, crd := range sourceCRDs(t) {
		seen[crd.name] = true
		history := recorded[crd.name]
		next := len(history) + 1
		switch {
		case len(history) == 0:
			t.Errorf("%s has no recorded spec: add %q: [%q] to %s", crd.name, crd.name, crd.digest, generationsFile)
			continue
		case crd.generation != strconv.Itoa(len(history)):
			t.Errorf("%s is at schema generation %q, and %s records %d specs for it: they must match",
				crd.name, crd.generation, generationsFile, len(history))
		case crd.digest != history[len(history)-1]:
			t.Errorf("the spec of %s changed under schema generation %s: raise the marker on the type to %d, "+
				"run make manifests and task helm:sync-crds, and append %q to its entry in %s",
				crd.name, crd.generation, next, crd.digest, generationsFile)
		}
		for i, d := range history {
			if j := slices.Index(history, d); j != i {
				t.Errorf("%s records the same spec for generations %d and %d", crd.name, j+1, i+1)
			}
		}
	}
	for name := range recorded {
		if !seen[name] {
			t.Errorf("%s records %s, which is not a CRD of %s", generationsFile, name, basesDir)
		}
	}
}

// TestChartCarriesTheSchemaGenerationOfTheSource: the CRDs the clusters install come from the
// loop-runtime-crds chart, whose templates task helm:sync-crds copies from the bases.
func TestChartCarriesTheSchemaGenerationOfTheSource(t *testing.T) {
	want := map[string]string{}
	for _, crd := range sourceCRDs(t) {
		want[crd.name] = crd.generation
	}
	chart := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")
	rendered := map[string]bool{}
	for _, values := range []string{"values-core.yaml", "values-cell.yaml"} {
		for _, u := range celltest.HelmTemplate(t, "loop-runtime-crds", chart, "--values", filepath.Join(chart, values)) {
			name := u.GetName()
			rendered[name] = true
			if got := u.GetAnnotations()[GenerationAnnotation]; got != want[name] {
				t.Errorf("the chart with %s renders %s at schema generation %q, the source is at %q: run task helm:sync-crds",
					values, name, got, want[name])
			}
		}
	}
	var missing []string
	for name := range want {
		if !rendered[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Errorf("neither values-core.yaml nor values-cell.yaml renders %s", strings.Join(missing, ", "))
	}
}
