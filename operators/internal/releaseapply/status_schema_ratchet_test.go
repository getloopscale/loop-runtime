// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// statusFieldPaths lists the JSON paths of every field of t, a list element written as [].
// It fails on a shape whose JSON paths it cannot list from the type alone: a map, an
// embedded or inline struct, an unnamed field, or a JSON marshaler other than metav1.Time.
func statusFieldPaths(t *testing.T, typ reflect.Type, prefix string) []string {
	t.Helper()
	var paths []string
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		if typ.Kind() == reflect.Slice {
			prefix += "[]"
		}
		typ = typ.Elem()
	}
	marshaler := reflect.TypeFor[json.Marshaler]()
	switch {
	case typ == reflect.TypeFor[metav1.Time]():
		return []string{prefix}
	case typ.Implements(marshaler) || reflect.PointerTo(typ).Implements(marshaler):
		t.Fatalf("%s (%s) has its own JSON encoding: list its fields in the status schema by hand and teach this walker the type", prefix, typ)
	case typ.Kind() == reflect.Map || typ.Kind() == reflect.Interface:
		t.Fatalf("%s (%s) has keys the type does not name: a status field set must be closed", prefix, typ)
	case typ.Kind() != reflect.Struct:
		return []string{prefix}
	}
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if f.Anonymous || name == "" {
			t.Fatalf("%s.%s is embedded or has no JSON name: its JSON path depends on encoding rules this walker does not follow", prefix, f.Name)
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		paths = append(paths, statusFieldPaths(t, f.Type, path)...)
	}
	return paths
}

// TestStatusSchemaVersionCoversEveryStatusField keeps the two-step rollout of a status field
// (loopruntimev1.EnvironmentReleaseStatusSchemaVersion) from resting on memory alone:
// status_schema_fields.json records the status fields each schema version knows.
// A field added to the type without a new schema version fails here, and so does a field
// a later version no longer knows.
func TestStatusSchemaVersionCoversEveryStatusField(t *testing.T) {
	raw, err := os.ReadFile("status_schema_fields.json")
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[string][]string{}
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	current := loopruntimev1.EnvironmentReleaseStatusSchemaVersion
	got := statusFieldPaths(t, reflect.TypeFor[loopruntimev1.EnvironmentReleaseStatus](), "")
	slices.Sort(got)
	want, ok := recorded[strconv.FormatInt(current, 10)]
	if !ok {
		t.Fatalf("status_schema_fields.json has no entry for status schema %d; record its fields: %q", current, got)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the status fields are %q, and schema %d records %q: a change of the status field set raises EnvironmentReleaseStatusSchemaVersion and records the new set under it",
			got, current, want)
	}
	for v := int64(1); v < current; v++ {
		older, ok := recorded[strconv.FormatInt(v, 10)]
		if !ok {
			t.Fatalf("status_schema_fields.json has no entry for status schema %d", v)
		}
		for _, f := range older {
			if !slices.Contains(want, f) {
				t.Errorf("schema %d knew %s and schema %d does not: a status field is never removed, an operator of schema %d would lose it", v, f, current, v)
			}
		}
	}
	if known := releaseapply.KnownSchema(releaseapply.FieldSince); known != current {
		t.Errorf("the embedded schema table knows schema %d, EnvironmentReleaseStatusSchemaVersion is %d", known, current)
	}
	for v := range recorded {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < 1 || n > current {
			t.Errorf("status_schema_fields.json records schema %q, outside 1..%d", v, current)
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

// TestStatusRequiresTheLowestSchemaThatKnowsItsFields: a status stamps the lowest schema that
// knows every field it holds, not the newest schema its writer knows, so the operator one
// release back keeps writing a status that holds none of the newer fields.
func TestStatusRequiresTheLowestSchemaThatKnowsItsFields(t *testing.T) {
	since, err := releaseapply.ParseFieldSince([]byte(`{
		"1": ["phase", "intent.epoch", "components[].name"],
		"2": ["phase", "intent.epoch", "components[].name", "intent.operation", "components[].zone", "extra.flag", "items[].name"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		status map[string]any
		want   int64
	}{
		{"fields_of_schema_1_alone", map[string]any{"phase": "Accepted", "intent": map[string]any{"epoch": int64(1)},
			"components": []any{map[string]any{"name": "web"}}}, 1},
		{"an_empty_status", map[string]any{}, 1},
		{"a_field_of_schema_2_in_the_intent", map[string]any{"intent": map[string]any{"epoch": int64(1), "operation": "op"}}, 2},
		{"a_field_of_schema_2_in_one_list_element", map[string]any{"components": []any{
			map[string]any{"name": "web"}, map[string]any{"name": "worker", "zone": "a"}}}, 2},
		{"an_empty_object_of_schema_2", map[string]any{"extra": map[string]any{}}, 2},
		{"an_empty_list_of_schema_2", map[string]any{"items": []any{}}, 2},
		{"an_empty_element_of_a_list_of_schema_2", map[string]any{"items": []any{map[string]any{}}}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := releaseapply.RequiredSchema(since, c.status)
			if err != nil || got != c.want {
				t.Errorf("required schema %d (%v); want %d", got, err, c.want)
			}
		})
	}
	for _, status := range []map[string]any{
		{"intent": map[string]any{"unrecorded": "x"}},
		{"unrecorded": map[string]any{}},
		{"unrecorded": []any{}},
	} {
		if _, err := releaseapply.RequiredSchema(since, status); !errors.Is(err, releaseapply.ErrUnknownStatusField) {
			t.Errorf("status %v, with a field the table does not record: %v; want ErrUnknownStatusField", status, err)
		}
	}
}
