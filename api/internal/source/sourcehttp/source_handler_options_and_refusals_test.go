// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// =============================================================================
// SourceHandler — construction and options
// =============================================================================

func TestNewSourceHandler_DefaultBucket(t *testing.T) {
	h := NewSourceHandler(nil, nil)
	if h.sourceBucket != "loop-runtime-builds" {
		t.Errorf("expected default bucket 'loop-runtime-builds', got %q", h.sourceBucket)
	}
}

func TestWithSourceBucket_OverridesDefault(t *testing.T) {
	h := NewSourceHandler(nil, nil, WithSourceBucket("custom-bucket"))
	if h.sourceBucket != "custom-bucket" {
		t.Errorf("expected 'custom-bucket', got %q", h.sourceBucket)
	}
}

func TestWithSourceBucket_EmptyKeepsDefault(t *testing.T) {
	h := NewSourceHandler(nil, nil, WithSourceBucket(""))
	if h.sourceBucket != "loop-runtime-builds" {
		t.Errorf("expected default bucket when empty string, got %q", h.sourceBucket)
	}
}

func TestSourceHandler_Upload_Unauthenticated(t *testing.T) {
	h := NewSourceHandler(nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", nil)
	w := httptest.NewRecorder()

	h.Upload(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestSourceHandler_Upload_ContentTooLarge(t *testing.T) {
	h := NewSourceHandler(nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", nil)
	req.ContentLength = maxUploadBodySize + 1
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Upload(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d body=%s", w.Code, w.Body.String())
	}
}

// The body of an upload carries the archive, services.json, the provenance and
// the multipart framing. An archive at the archive limit must not be refused
// for the length of the envelope around it.
func TestAnUploadWhoseArchiveIsAtTheLimitIsNotRefusedForItsEnvelope(t *testing.T) {
	h := NewSourceHandler(nil, nil)
	body := bytes.NewBufferString("not-valid-multipart")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=invalid")
	req.ContentLength = maxBundleSize + maxServicesJSONSize + 4096
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Upload(w, req)

	if w.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("an envelope around an archive at the limit was refused for its length: %s", w.Body.String())
	}
}

// The archive part itself is bounded by the archive limit, whatever room the
// envelope leaves.
func TestTheArchivePartIsBoundedByTheArchiveLimit(t *testing.T) {
	const limit = 10
	file, rej := copyToTempFile(strings.NewReader(strings.Repeat("a", limit)), limit)
	if rej != nil {
		t.Fatalf("an archive part at the limit was refused: %v", rej.err)
	}
	_ = file.Close()
	_ = os.Remove(file.Name())

	if _, rej := copyToTempFile(strings.NewReader(strings.Repeat("a", limit+1)), limit); rej == nil || !errors.Is(rej.err, loopruntimeerrors.ErrPayloadTooLarge) {
		t.Fatalf("an archive part past the limit was accepted, rejection %v", rej)
	}
}

func TestSourceHandler_Upload_InvalidMultipart(t *testing.T) {
	h := NewSourceHandler(nil, nil)
	body := bytes.NewBufferString("not-valid-multipart")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=invalid")
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Upload(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
}

// =============================================================================
// Rollback — isLockTimeout
// =============================================================================

// =============================================================================
// Rollback — edge cases
// =============================================================================
