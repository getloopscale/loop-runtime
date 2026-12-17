// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// Each service account that may post events to /internal/v1/events, with the event types it
// may post, read from one JSON object.
func TestLoad_ReadsThePlatformEventSources(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_PLATFORM_EVENT_SOURCES",
		`{"system:serviceaccount:loop-runtime-data-plane:loopdatabases":["database.size_warning","database.read_only","database.blocked"]}`)
	cfg := Load()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	got, err := cfg.PlatformEventSources()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"system:serviceaccount:loop-runtime-data-plane:loopdatabases": {"database.size_warning", "database.read_only", "database.blocked"},
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("PlatformEventSources() = %v, want %v", got, want)
	}
}

func TestLoad_UnsetPlatformEventSourcesIsNone(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_PLATFORM_EVENT_SOURCES", "")
	got, err := Load().PlatformEventSources()
	if err != nil || len(got) != 0 {
		t.Fatalf("PlatformEventSources() = %v, %v; want none", got, err)
	}
}

// A source that would let the route record something nobody meant is a boot error: not JSON,
// a caller that is not a service account, a type that is not dotted lower case, a deploy
// type (the API's own), or an account with no type at all.
func TestLoad_RefusesPlatformEventSourcesThatCannotBeRight(t *testing.T) {
	for name, value := range map[string]string{
		"not JSON":              `system:serviceaccount:a:b=database.read_only`,
		"not a service account": `{"loopdatabases":["database.read_only"]}`,
		"a type without a dot":  `{"system:serviceaccount:a:b":["readonly"]}`,
		"a type in capitals":    `{"system:serviceaccount:a:b":["Database.ReadOnly"]}`,
		"a deploy type":         `{"system:serviceaccount:a:b":["deploy.succeeded"]}`,
		"no types":              `{"system:serviceaccount:a:b":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_PLATFORM_EVENT_SOURCES", value)
			err := Load().Validate()
			if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_PLATFORM_EVENT_SOURCES") {
				t.Fatalf("Validate() = %v, want an error naming LOOP_RUNTIME_PLATFORM_EVENT_SOURCES", err)
			}
		})
	}
}
