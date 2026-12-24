// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// statusFieldPaths lists the JSON paths of every field of t, a list element written as [].
func statusFieldPaths(t reflect.Type, prefix string) []string {
	var paths []string
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		if t.Kind() == reflect.Slice {
			prefix += "[]"
		}
		t = t.Elem()
	}
	marshaler := reflect.TypeFor[json.Marshaler]()
	if t.Kind() != reflect.Struct || t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
		return []string{prefix}
	}
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		paths = append(paths, statusFieldPaths(f.Type, path)...)
	}
	return paths
}

// TestStatusSchemaVersionCoversEveryStatusField keeps the two-step rollout of a status field
// (loopruntimev1.EnvironmentReleaseStatusSchemaVersion) from resting on memory alone:
// testdata/status_schema_fields.json records the status fields each schema version knows.
// A field added to the type without a new schema version fails here, and so does a field
// a later version no longer knows.
func TestStatusSchemaVersionCoversEveryStatusField(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "status_schema_fields.json"))
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[string][]string{}
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	current := loopruntimev1.EnvironmentReleaseStatusSchemaVersion
	got := statusFieldPaths(reflect.TypeFor[loopruntimev1.EnvironmentReleaseStatus](), "")
	slices.Sort(got)
	want, ok := recorded[strconv.FormatInt(current, 10)]
	if !ok {
		t.Fatalf("testdata/status_schema_fields.json has no entry for status schema %d; record its fields: %q", current, got)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the status fields are %q, and schema %d records %q: a change of the status field set raises EnvironmentReleaseStatusSchemaVersion and records the new set under it",
			got, current, want)
	}
	for v := int64(1); v < current; v++ {
		older, ok := recorded[strconv.FormatInt(v, 10)]
		if !ok {
			t.Fatalf("testdata/status_schema_fields.json has no entry for status schema %d", v)
		}
		for _, f := range older {
			if !slices.Contains(want, f) {
				t.Errorf("schema %d knew %s and schema %d does not: a status field is never removed, an operator of schema %d would lose it", v, f, current, v)
			}
		}
	}
	for v := range recorded {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < 1 || n > current {
			t.Errorf("testdata/status_schema_fields.json records schema %q, outside 1..%d", v, current)
		}
	}
}

// TestEnvironmentReleaseServesOneStoredVersion holds the CRD's version policy: v1 is the
// only served version and the storage version, so no conversion runs and no field can be
// lost in one. A second version comes with a conversion that round-trips every field of
// both versions and a test of it; this test then changes with it.
func TestEnvironmentReleaseServesOneStoredVersion(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_environmentreleases.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			PreserveUnknownFields bool `json:"preserveUnknownFields"`
			Versions              []struct {
				Name    string `json:"name"`
				Served  bool   `json:"served"`
				Storage bool   `json:"storage"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Name != "v1" || !crd.Spec.Versions[0].Served || !crd.Spec.Versions[0].Storage {
		t.Errorf("versions %+v; want v1 alone, served and stored, until a conversion with a round-trip test exists", crd.Spec.Versions)
	}
	if crd.Spec.PreserveUnknownFields {
		t.Error("the CRD preserves unknown fields; want a structural schema")
	}
}
