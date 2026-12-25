// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// provenanceUpload is an upload that names the commit its tree was taken from
// and whether the work tree had changes the commit does not hold.
func provenanceUpload(t *testing.T, h *SourceHandler, commit, modified string) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("services_json", validServicesJSON); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteField("source_commit", commit); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteField("source_tree_modified", modified); err != nil {
		t.Fatal(err)
	}
	part, err := w.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(projectTarGz(t)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	h.Upload(rec, routestest.WithAuth(req, routestest.DefaultUserContext()))
	var answer map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &answer)
	return rec.Code, answer
}

// An upload's identity is its tree; the commit it came from is provenance of
// that one upload, kept beside the reference and answered back, never in
// place of the reference.
func TestUploadKeepsTheCommitItCameFromAsProvenance(t *testing.T) {
	archives := newMemoryArchives()
	h := NewSourceHandler(newMemoryObjects(), archives)
	commit := strings.Repeat("ab", 20)

	code, body := provenanceUpload(t, h, commit, "true")

	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	digest, _ := body["source_digest"].(string)
	if body["commit_sha"] != sourcearchive.UploadRef(digest) {
		t.Fatalf("commit_sha = %v, want the reference %s", body["commit_sha"], sourcearchive.UploadRef(digest))
	}
	if body["source_commit"] != commit || body["source_tree_modified"] != true {
		t.Fatalf("answer %v does not carry the provenance it was sent", body)
	}
	rec, err := archives.Lookup(t.Context(), routestest.DefaultUserContext().TenantID, sourcearchive.UploadRef(digest))
	if err != nil || rec.CommitSHA != commit || !rec.TreeModified || rec.Origin != sourcearchive.OriginUpload {
		t.Fatalf("recorded %+v, %v; want the upload's commit and a modified tree", rec, err)
	}
}

func TestUploadRefusesProvenanceItCannotKeep(t *testing.T) {
	cases := map[string][2]string{
		"short commit":      {"abc123", "false"},
		"uppercase commit":  {strings.Repeat("AB", 20), "false"},
		"modified not bool": {strings.Repeat("ab", 20), "yes"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			objects, archives := newMemoryObjects(), newMemoryArchives()
			code, body := provenanceUpload(t, NewSourceHandler(objects, archives), c[0], c[1])
			if code != http.StatusUnprocessableEntity || body["code"] != "VALIDATION_FAILED" {
				t.Fatalf("want 422 VALIDATION_FAILED, as every malformed field of the form answers, got %d %v", code, body)
			}
			if len(objects.objects) != 0 || len(archives.records) != 0 {
				t.Fatal("refused provenance left an object or a record")
			}
		})
	}
}
