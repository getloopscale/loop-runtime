// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"net/http"
	"testing"
)

// An uploaded project is read under the descriptor schema a push from GitHub is
// read with (#1375): a loopscale.yaml or loopzero.yaml the push would refuse is
// refused on upload, field by field, before anything is stored. A project with
// no descriptor deploys from its services.json alone.
func TestUploadRefusesADescriptorAPushWouldRefuse(t *testing.T) {
	const app = "apps:\n  web:\n    runtime: node\n    start: node server.js\n"
	cases := map[string]struct {
		entries []tarEntry
		fields  []string
	}{
		"quoted port": {
			entries: []tarEntry{{name: "loopscale.yaml", body: app + "    port: \"8080\"\n"}},
			fields:  []string{`apps.web.port: expected integer, got string "8080"`},
		},
		"unknown fields": {
			entries: []tarEntry{{name: "loopzero.yaml", body: app + "    replica: 3\n    healthCheck: /ready\n"}},
			fields: []string{
				`apps.web.healthCheck: unknown field, did you mean "healthcheck"?`,
				`apps.web.replica: unknown field, did you mean "replicas"?`,
			},
		},
		"the descriptor the platform reads first": {
			entries: []tarEntry{
				{name: "loopscale.yaml", body: "aps: {}\n"},
				{name: "loopzero.yaml", body: app},
			},
			fields: []string{"apps: missing required field", `aps: unknown field, did you mean "apps"?`},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objects, archives := newMemoryObjects(), newMemoryArchives()
			entries := append([]tarEntry{{name: "server.js", body: "x"}}, tc.entries...)

			code, body := upload(t, NewSourceHandler(objects, archives), sourceTarGz(t, entries...))

			if code != http.StatusBadRequest || body["code"] != "INVALID_DEPLOY_DESCRIPTOR" {
				t.Fatalf("want 400 INVALID_DEPLOY_DESCRIPTOR, got %d %v", code, body)
			}
			got := fieldMessages(t, body)
			if len(got) != len(tc.fields) {
				t.Fatalf("errors %v, want %v", got, tc.fields)
			}
			for i := range got {
				if got[i] != tc.fields[i] {
					t.Fatalf("errors %v, want %v", got, tc.fields)
				}
			}
			if len(objects.objects) != 0 || len(archives.records) != 0 {
				t.Fatalf("a refused upload left %d objects and %d records", len(objects.objects), len(archives.records))
			}
		})
	}
}

func TestUploadTakesAValidDescriptorAndAProjectWithoutOne(t *testing.T) {
	for name, entries := range map[string][]tarEntry{
		"valid descriptor":           {{name: "server.js", body: "x"}, {name: "loopscale.yaml", body: "apps:\n  web:\n    runtime: node\n    start: node server.js\n"}},
		"no descriptor":              {{name: "server.js", body: "x"}},
		"one in a subdirectory only": {{name: "server.js", body: "x"}, {name: "sub/loopscale.yaml", body: "not: [valid"}},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := upload(t, NewSourceHandler(newMemoryObjects(), newMemoryArchives()), sourceTarGz(t, entries...))
			if code != http.StatusOK {
				t.Fatalf("status %d: %v", code, body)
			}
		})
	}
}

// fieldMessages is "<field>: <message>" for each field error of a refusal.
func fieldMessages(t *testing.T, body map[string]any) []string {
	t.Helper()
	list, _ := body["errors"].([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		field, _ := m["field"].(string)
		message, _ := m["message"].(string)
		out = append(out, field+": "+message)
	}
	return out
}
