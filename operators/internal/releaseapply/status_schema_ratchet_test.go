// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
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

// TestStatusSchemaFollowsThePublishedReleases holds the status schema table and
// EnvironmentReleaseStatusWritableSchemaVersion to the releases of the operator, read from
// the release tags: a fact a change cannot assert for itself.
//
//   - The field set of a schema a release published never changes: a field added to it
//     would be written under a schema the release one back already claims to know.
//   - The operator writes the fields of a schema only once a published release knows that
//     schema without writing it: the release that introduces a schema never writes it, so
//     the release one back keeps operating on every status this one writes.
func TestStatusSchemaFollowsThePublishedReleases(t *testing.T) {
	writable := loopruntimev1.EnvironmentReleaseStatusWritableSchemaVersion
	current := loopruntimev1.EnvironmentReleaseStatusSchemaVersion
	if writable < 1 || writable > current {
		t.Fatalf("EnvironmentReleaseStatusWritableSchemaVersion is %d, outside 1..%d (EnvironmentReleaseStatusSchemaVersion)", writable, current)
	}
	raw, err := os.ReadFile("status_schema_fields.json")
	if err != nil {
		t.Fatal(err)
	}
	table := map[string][]string{}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "tag", "--list", "v*").Output()
	if err != nil {
		t.Fatalf("list the release tags: %v", err)
	}
	var releases []publishedRelease
	for _, tag := range strings.Fields(string(out)) {
		if !releaseTag.MatchString(tag) {
			continue
		}
		r := publishedRelease{tag: tag, writable: 1}
		if raw, ok := gitShow(t, tag, "status_schema_fields.json"); ok {
			if err := json.Unmarshal(raw, &r.table); err != nil {
				t.Fatalf("the status schema table of release %s: %v", tag, err)
			}
		}
		if raw, ok := gitShow(t, tag, "../../api/v1/delivery_types.go"); ok {
			if m := writableDeclaration.FindSubmatch(raw); m != nil {
				if r.writable, err = strconv.ParseInt(string(m[1]), 10, 64); err != nil {
					t.Fatalf("the writable status schema of release %s: %v", tag, err)
				}
			}
		}
		releases = append(releases, r)
	}
	if len(releases) == 0 {
		t.Fatal("this clone has no release tags, and they are what proves a schema was published: fetch them (git fetch --tags)")
	}
	for _, err := range checkPublished(releases, table, writable) {
		t.Error(err)
	}
}

// releaseTag is the tag of a published release of loop-runtime: a version with no
// prerelease part.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// writableDeclaration is the declaration of EnvironmentReleaseStatusWritableSchemaVersion.
var writableDeclaration = regexp.MustCompile(`(?m)^const EnvironmentReleaseStatusWritableSchemaVersion int64 = ([0-9]+)$`)

// gitShow is the file at path, relative to this package, in the tree of tag, and false
// when the tree of tag does not hold it.
func gitShow(t *testing.T, tag, path string) ([]byte, bool) {
	t.Helper()
	cmd := exec.Command("git", "show", tag+":./"+path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, true
	}
	if msg := stderr.String(); strings.Contains(msg, "exists on disk, but not in") || strings.Contains(msg, "does not exist in") {
		return nil, false
	}
	t.Fatalf("git show %s:./%s: %v: %s", tag, path, err, stderr.String())
	return nil, false
}

// publishedRelease is what a release of the operator published: its status schema table,
// nil for a release cut before the table existed, and the newest schema it writes.
type publishedRelease struct {
	tag      string
	table    map[string][]string
	writable int64
}

// checkPublished is every way table and writable break what releases published.
func checkPublished(releases []publishedRelease, table map[string][]string, writable int64) []error {
	var errs []error
	knownUnwritten := writable == 1
	for _, r := range releases {
		for v, fields := range r.table {
			got := slices.Clone(table[v])
			want := slices.Clone(fields)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				errs = append(errs, fmt.Errorf("release %s published status schema %s with the fields %q, and the table now records %q: the fields of a published schema never change; add a field under a new schema", r.tag, v, want, got))
			}
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n == writable && r.writable < writable {
				knownUnwritten = true
			}
		}
	}
	if !knownUnwritten {
		errs = append(errs, fmt.Errorf("status schema %d is writable, and no published release knows it without writing it: the release that introduces a status schema does not write its fields; raise EnvironmentReleaseStatusWritableSchemaVersion in a release after one that ships schema %d", writable, writable))
	}
	return errs
}

func TestCheckPublishedHoldsTheTableToTheReleases(t *testing.T) {
	one := map[string][]string{"1": {"intent", "phase"}}
	two := map[string][]string{"1": {"intent", "phase"}, "2": {"intent", "phase", "new"}}
	for _, tc := range []struct {
		name     string
		releases []publishedRelease
		table    map[string][]string
		writable int64
		want     []string
	}{
		{"releases before the table, schema 1 writable", []publishedRelease{{"v0.5.0", nil, 1}}, one, 1, nil},
		{"the published schema 1, written", []publishedRelease{{"v0.5.0", nil, 1}, {"v0.6.0", one, 1}}, one, 1, nil},
		{"a field added to the published schema 1", []publishedRelease{{"v0.6.0", one, 1}},
			map[string][]string{"1": {"intent", "phase", "late"}}, 1, []string{"release v0.6.0 published status schema 1"}},
		{"a field removed from the published schema 1", []publishedRelease{{"v0.6.0", one, 1}},
			map[string][]string{"1": {"intent"}}, 1, []string{"release v0.6.0 published status schema 1"}},
		{"schema 2 written before a release knows it", []publishedRelease{{"v0.6.0", one, 1}}, two, 2, []string{"status schema 2 is writable"}},
		{"schema 2 written by the release that introduces it", []publishedRelease{{"v0.6.0", one, 1}, {"v0.7.0", two, 2}}, two, 2, []string{"status schema 2 is writable"}},
		{"schema 2 written after a release that knows it", []publishedRelease{{"v0.6.0", one, 1}, {"v0.7.0", two, 1}}, two, 2, nil},
		{"schema 2 written after it, and the release after that", []publishedRelease{{"v0.7.0", two, 1}, {"v0.8.0", two, 2}}, two, 2, nil},
	} {
		errs := checkPublished(tc.releases, tc.table, tc.writable)
		if len(errs) != len(tc.want) {
			t.Errorf("%s: %v; want %d failures", tc.name, errs, len(tc.want))
			continue
		}
		for i, want := range tc.want {
			if !strings.Contains(errs[i].Error(), want) {
				t.Errorf("%s: %v; want %q", tc.name, errs[i], want)
			}
		}
	}
}

func TestParseFieldSinceRefusesANonCanonicalVersion(t *testing.T) {
	// "01" would read as schema 1 and give its fields the age of a published schema.
	for _, key := range []string{"01", "+1", "0", "-1", "x"} {
		if _, err := releaseapply.ParseFieldSince([]byte(`{"1": ["intent"], "` + key + `": ["late"]}`)); err == nil {
			t.Errorf("ParseFieldSince with schema %q: nil error; want a failure", key)
		}
	}
}
