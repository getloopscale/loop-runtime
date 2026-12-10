// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	goJWT "github.com/golang-jwt/jwt/v5"
)

// multipartParts reads a recorded multipart body into "name|filename" -> content.
func multipartParts(t *testing.T, call recordedCall) map[string]string {
	t.Helper()
	_, params, err := mime.ParseMediaType(call.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("content type %q: %v", call.Header.Get("Content-Type"), err)
	}
	parts := map[string]string{}
	mr := multipart.NewReader(bytes.NewReader(call.Body), params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		// The API reads the path inside the artifact from the raw filename parameter.
		_, disp, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
		raw, _ := io.ReadAll(p)
		parts[p.FormName()+"|"+disp["filename"]] = string(raw)
	}
	return parts
}

func TestPublishArtifactSendsTheTitleAndEachFileWithItsPath(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/artifacts", http.StatusCreated, `{"id":"art_1","url":"https://a.example.test/art_1"}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	res, text := callTool(t, cs, "publish_artifact", map[string]any{
		"title": "Report",
		"files": []any{
			map[string]any{"path": "index.html", "content": "<h1>hi</h1>"},
			map[string]any{"path": "img/logo.png", "content": base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'}), "encoding": "base64"},
		},
	})
	if res.IsError || !strings.Contains(text, "art_1") {
		t.Fatalf("publish_artifact: %s", text)
	}
	parts := multipartParts(t, h.engine.last(t))
	want := map[string]string{"title|": "Report", "file|index.html": "<h1>hi</h1>", "file|img/logo.png": "\x89PNG"}
	for k, v := range want {
		if parts[k] != v {
			t.Errorf("part %s = %q, want %q (parts %v)", k, parts[k], v, parts)
		}
	}
	if len(parts) != len(want) {
		t.Errorf("parts = %v", parts)
	}
}

func TestPublishArtifactWithAnIDPublishesANewVersion(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/artifacts/art_1/versions", http.StatusCreated, `{"id":"art_1","version":2}`)
	cs := h.connect(t, h.issuer.token(t, nil))
	res, text := callTool(t, cs, "publish_artifact", map[string]any{
		"artifact_id": "art_1", "files": []any{map[string]any{"path": "index.html", "content": "v2"}},
	})
	if res.IsError {
		t.Fatalf("publish_artifact: %s", text)
	}
	if call := h.engine.last(t); call.Path != "/api/v1/artifacts/art_1/versions" {
		t.Errorf("called %s", call.Path)
	}
}

func TestPublishArtifactRefusesBadFilesAndMissingScope(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, nil))
	for _, files := range [][]any{
		{map[string]any{"path": "../escape.html", "content": "x"}},
		{map[string]any{"path": "/abs.html", "content": "x"}},
		{},
	} {
		if res, text := callTool(t, cs, "publish_artifact", map[string]any{"title": "t", "files": files}); !res.IsError {
			t.Errorf("%v was accepted: %s", files, text)
		}
	}
	readOnly := h.connect(t, h.issuer.token(t, func(c goJWT.MapClaims) { c["scp"] = []string{"platform.read"} }))
	res, text := callTool(t, readOnly, "publish_artifact", map[string]any{"title": "t", "files": []any{map[string]any{"path": "index.html", "content": "x"}}})
	if !res.IsError || !strings.Contains(text, "platform.write") {
		t.Errorf("without platform.write: isError=%v %s", res.IsError, text)
	}
	if h.engine.count() != 0 {
		t.Errorf("the engine was called %d times", h.engine.count())
	}
}
