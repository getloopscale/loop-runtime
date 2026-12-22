// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourceupload

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUploadReportsARejectedUploadWithItsBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"code":"VALIDATION_FAILED"}`)
	}))
	defer srv.Close()

	_, err := Upload(t.Context(), srv.Client(), srv.URL, func(*http.Request) {}, []byte("{}"), nil)

	if err == nil || !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), "VALIDATION_FAILED") {
		t.Fatalf("err = %v, want the 422 and its body", err)
	}
}

func TestUploadRefusesAnAnswerWithoutACommit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	_, err := Upload(t.Context(), srv.Client(), srv.URL, func(*http.Request) {}, []byte("{}"), nil)

	if err == nil || !strings.Contains(err.Error(), "commit_sha") {
		t.Fatalf("err = %v, want a missing commit_sha refused", err)
	}
}

// A monorepo app names its directory in the build; services.json has no field for it.
func TestAPathGoesToTheBuildAndNotToServicesJSON(t *testing.T) {
	services := []Service{{Name: "api", Runtime: "node", Port: 3000, Start: "node dist/main.js", Path: "apps/api"}}
	raw, err := ServicesJSON("shop", services)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "apps/api") {
		t.Fatalf("services.json carries the path: %s", raw)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded["version"] != float64(2) || decoded["project"] != "shop" {
		t.Fatalf("services.json = %s (%v), want version 2 of project shop", raw, err)
	}
	if got := BuildApps(services)[0]["path"]; got != "apps/api" {
		t.Fatalf("build app path = %v, want apps/api", got)
	}
}
