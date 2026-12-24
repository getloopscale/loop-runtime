// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package descriptor

import (
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func schemaObject(t *testing.T, pointer ...string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(SchemaJSON, &doc); err != nil {
		t.Fatal(err)
	}
	node := doc
	for _, token := range pointer {
		next, ok := node[token].(map[string]any)
		if !ok {
			t.Fatalf("the schema has no object at %v", pointer)
		}
		node = next
	}
	return node
}

func jsonFields(t reflect.Type) []string {
	fields := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
	}
	sort.Strings(fields)
	return fields
}

func schemaFields(t *testing.T, pointer ...string) []string {
	props, _ := schemaObject(t, pointer...)["properties"].(map[string]any)
	fields := make([]string, 0, len(props))
	for k := range props {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	return fields
}

// The Go types read exactly the fields the schema declares, at every level, so
// the schema stays the one source of the descriptor's shape.
func TestTheGoTypesDeclareTheFieldsOfTheSchema(t *testing.T) {
	cases := []struct {
		name    string
		goType  reflect.Type
		pointer []string
	}{
		{"descriptor", reflect.TypeOf(rawDescriptor{}), nil},
		{"app", reflect.TypeOf(rawApp{}), []string{"$defs", "app"}},
		{"autoscaling", reflect.TypeOf(rawAutoscaling{}), []string{"$defs", "app", "properties", "autoscaling"}},
	}
	for _, tc := range cases {
		if got, want := jsonFields(tc.goType), schemaFields(t, tc.pointer...); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the Go type reads %v, the schema declares %v", tc.name, got, want)
		}
	}
}

// Every keyword the schema uses has a message of its own: a keyword the
// renderer does not know would reach the user as its name.
func TestTheSchemaUsesOnlyKeywordsWithAMessage(t *testing.T) {
	known := map[string]bool{
		"$schema": true, "$id": true, "$defs": true, "$ref": true, "title": true, "description": true,
		"properties": true, "x-pattern-hint": true,
		"type": true, "enum": true, "required": true, "additionalProperties": true, "propertyNames": true,
		"minimum": true, "maximum": true, "minLength": true, "maxLength": true, "pattern": true,
		"minProperties": true, "maxProperties": true, "items": true, "maxItems": true, "not": true, "x-not-hint": true,
	}
	var walk func(node map[string]any, at string)
	walk = func(node map[string]any, at string) {
		for k, v := range node {
			if !known[k] {
				t.Errorf("%s uses %q, which has no message", at, k)
			}
			child, ok := v.(map[string]any)
			if !ok {
				continue
			}
			switch k {
			case "properties", "$defs":
				for name, sub := range child {
					walk(sub.(map[string]any), at+"/"+k+"/"+name)
				}
			default:
				walk(child, at+"/"+k)
			}
		}
	}
	walk(schemaObject(t), "#")
	if _, ok := schemaObject(t, "properties", "project")["x-pattern-hint"]; !ok {
		t.Error("a pattern needs an x-pattern-hint to say what it wants")
	}
}

func TestParseRefusesADescriptorPastTheSizeBound(t *testing.T) {
	content := []byte("apps:\n  web:\n    runtime: node\n    start: node server.js\n" + "#" + strings.Repeat("x", MaxBytes))

	_, err := Parse(content)

	var invalid *Error
	if !errors.As(err, &invalid) || invalid.Reason != "is larger than 1048576 bytes" {
		t.Fatalf("Parse = %v, want the size bound named", err)
	}
}

// A document that nests past any field of the schema is refused before it is
// walked any further.
func TestParseRefusesADocumentThatNestsTooDeep(t *testing.T) {
	content := "apps:\n  web:\n    runtime: node\n    start: x\nextra: " + strings.Repeat("[", maxDepth+2) + strings.Repeat("]", maxDepth+2) + "\n"

	_, err := Parse([]byte(content))

	var invalid *Error
	if !errors.As(err, &invalid) || !strings.Contains(invalid.Reason, "nests deeper than 64 levels") {
		t.Fatalf("Parse = %v, want the depth bound named", err)
	}
}

func TestJSNumberWritesWhatJavaScriptWrites(t *testing.T) {
	cases := map[float64]string{
		0: "0", 8080: "8080", -1: "-1", 8080.5: "8080.5", 0.1: "0.1", 1e21: "1e+21", 1.5e30: "1.5e+30",
		123456789012345680000: "123456789012345680000", 0.000001: "0.000001", 1e-7: "1e-7", 2.5e-8: "2.5e-8",
	}
	for v, want := range cases {
		if got := jsNumber(v); got != want {
			t.Errorf("jsNumber(%v) = %q, want %q", v, got, want)
		}
	}
}
