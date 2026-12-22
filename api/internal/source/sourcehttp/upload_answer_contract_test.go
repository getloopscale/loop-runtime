// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// uploadAnswerSchema is the schema engine.yaml gives the 200 answer of
// POST /api/v1/source/upload.
func uploadAnswerSchema(t *testing.T) *openapi3.Schema {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile("../../../openapi/engine.yaml")
	if err != nil {
		t.Fatalf("load engine.yaml: %v", err)
	}
	op := doc.Paths.Find("/api/v1/source/upload").Post
	ok := op.Responses.Status(http.StatusOK)
	if ok == nil || ok.Value.Content.Get("application/json") == nil {
		t.Fatal("engine.yaml gives the upload no 200 JSON answer")
	}
	return ok.Value.Content.Get("application/json").Schema.Value
}

// The CLI starts a build only from an upload answer whose commit_sha is
// ch-<source_digest>, with a positive size and the apps. engine.yaml states
// that answer, and the handler's real answer meets it.
func TestTheUploadAnswerMeetsTheContractEngineYamlStates(t *testing.T) {
	schema := uploadAnswerSchema(t)
	code, body := upload(t, NewSourceHandler(newMemoryObjects(), newMemoryArchives()), projectTarGz(t))
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	if err := schema.VisitJSON(body); err != nil {
		t.Fatalf("the upload answer %v does not meet engine.yaml: %v", body, err)
	}
}

// The schema refuses the answers the CLI refuses: one without the digest, the
// size or the apps, a size that is not a positive integer, and a reference
// that is not ch-<64 hex>.
func TestEngineYamlRefusesTheUploadAnswersTheCLIRefuses(t *testing.T) {
	schema := uploadAnswerSchema(t)
	valid := func() map[string]any {
		return map[string]any{"commit_sha": "ch-" + hex64, "source_digest": hex64, "source_size": 10, "apps": []any{"web"}}
	}
	for name, change := range map[string]func(map[string]any){
		"no source_digest":         func(a map[string]any) { delete(a, "source_digest") },
		"no source_size":           func(a map[string]any) { delete(a, "source_size") },
		"no commit_sha":            func(a map[string]any) { delete(a, "commit_sha") },
		"no apps":                  func(a map[string]any) { delete(a, "apps") },
		"a size of zero":           func(a map[string]any) { a["source_size"] = 0 },
		"a fractional size":        func(a map[string]any) { a["source_size"] = 1.5 },
		"a digest that is not hex": func(a map[string]any) { a["source_digest"] = "xyz" },
		"a reference without ch-":  func(a map[string]any) { a["commit_sha"] = hex64 },
	} {
		t.Run(name, func(t *testing.T) {
			answer := valid()
			change(answer)
			raw, _ := json.Marshal(answer)
			var decoded any
			_ = json.Unmarshal(raw, &decoded)
			if err := schema.VisitJSON(decoded); err == nil {
				t.Fatalf("engine.yaml accepts %s", raw)
			}
		})
	}
	raw, _ := json.Marshal(valid())
	var decoded any
	_ = json.Unmarshal(raw, &decoded)
	if err := schema.VisitJSON(decoded); err != nil {
		t.Fatalf("engine.yaml refuses a valid answer %s: %v", raw, err)
	}
}

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
