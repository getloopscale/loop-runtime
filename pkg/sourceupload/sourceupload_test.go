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

// A build starts only from an answer that describes the archive the API stored:
// the reference is ch-<source_digest>, the digest is 64 hex, the size a
// positive integer and the apps a list of names. Any other answer is refused
// before a build names it.
func TestUploadRefusesAnAnswerThatDoesNotDescribeTheStoredArchive(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	valid := `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":10,"apps":["web"]}`
	for name, answer := range map[string]string{
		"no source_digest":                `{"commit_sha":"ch-` + digest + `","source_size":10,"apps":["web"]}`,
		"a reference of another digest":   `{"commit_sha":"ch-` + strings.Repeat("cd", 32) + `","source_digest":"` + digest + `","source_size":10,"apps":["web"]}`,
		"a reference without ch-":         `{"commit_sha":"` + digest + `","source_digest":"` + digest + `","source_size":10,"apps":["web"]}`,
		"a digest that is not 64 hex":     `{"commit_sha":"ch-xyz","source_digest":"xyz","source_size":10,"apps":["web"]}`,
		"no source_size":                  `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","apps":["web"]}`,
		"a size of zero":                  `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":0,"apps":["web"]}`,
		"a fractional size":               `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":1.5,"apps":["web"]}`,
		"no apps":                         `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":10}`,
		"apps that are not names":         `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":10,"apps":[1]}`,
		"an app that is null":             `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":10,"apps":["web",null]}`,
		"a digest that is a list":         `{"commit_sha":"ch-` + digest + `","source_digest":["` + digest + `"],"source_size":10,"apps":["web"]}`,
		"an answer that is not an object": `null`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, answer)
			}))
			defer srv.Close()

			id, err := Upload(t.Context(), srv.Client(), srv.URL, func(*http.Request) {}, []byte("{}"), nil)

			if err == nil {
				t.Fatalf("Upload accepted %s as %q", answer, id)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, valid)
	}))
	defer srv.Close()
	if id, err := Upload(t.Context(), srv.Client(), srv.URL, func(*http.Request) {}, []byte("{}"), nil); err != nil || id != "ch-"+digest {
		t.Fatalf("Upload of a valid answer = %q, %v", id, err)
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
