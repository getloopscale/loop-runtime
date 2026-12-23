// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package wiringtest checks, in the tests of a binary's composition root, that every setting
// a dependency struct takes from the configuration reached it.
package wiringtest

import (
	"reflect"
	"testing"
)

// RequireScalarsSet fails t for every exported field of the struct v that is a bool, a string
// or a number (time.Duration included) and holds its zero value. Such fields carry settings
// from the configuration; a zero one is a setting the composition root never passed. exempt
// names a field that may stay zero, with the reason.
func RequireScalarsSet(t testing.TB, v any, exempt map[string]string) {
	t.Helper()
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Struct {
		t.Fatalf("wiringtest: %T is not a struct", v)
	}
	for i := range rv.NumField() {
		field := rv.Type().Field(i)
		if !field.IsExported() {
			continue
		}
		if _, ok := exempt[field.Name]; ok {
			continue
		}
		switch field.Type.Kind() {
		case reflect.Bool, reflect.String,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
			if rv.Field(i).IsZero() {
				t.Errorf("%s.%s is not set from the configuration", rv.Type().Name(), field.Name)
			}
		}
	}
}
