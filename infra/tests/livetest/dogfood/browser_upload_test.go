// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const consoleOrigin = "https://app.example.com"

// bucket answers as S3 does: with allowed set, it grants that origin what the console's upload
// needs; without, it has no CORS rule and refuses every preflight, though it still stores a PUT.
type bucket struct {
	allowed string
	methods string
	headers string
	stored  string
	put     http.Header
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	granted := b.allowed != "" && (b.allowed == "*" || r.Header.Get("Origin") == b.allowed)
	if granted {
		w.Header().Set("Access-Control-Allow-Origin", b.allowed)
	}
	if r.Method == http.MethodOptions {
		if !granted {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", b.methods)
		w.Header().Set("Access-Control-Allow-Headers", b.headers)
		return
	}
	body, _ := io.ReadAll(r.Body)
	b.stored, b.put = string(body), r.Header
}

func upload(t *testing.T, b *bucket, origin string) error {
	t.Helper()
	server := httptest.NewServer(b)
	defer server.Close()
	return BrowserUpload(context.Background(), server.Client(), server.URL+"/bucket/file?X-Amz-Signature=x", origin, "text/plain", "content")
}

func TestABrowserUploadsToABucketThatAllowsTheConsole(t *testing.T) {
	b := &bucket{allowed: consoleOrigin, methods: "GET, PUT, HEAD", headers: "content-type"}
	if err := upload(t, b, consoleOrigin); err != nil {
		t.Fatal(err)
	}
	if b.stored != "content" {
		t.Errorf("the bucket stored %q", b.stored)
	}
	// What Chrome adds to the console's upload. The emulator refused these headers while the
	// journey, which left them out, passed (#314).
	for name, want := range map[string]string{"Origin": consoleOrigin, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"} {
		if got := b.put.Get(name); got != want {
			t.Errorf("the upload sends %s %q, want %q", name, got, want)
		}
	}
}

func TestABrowserUploadFailsWhereTheBucketDoesNotAllowIt(t *testing.T) {
	for name, b := range map[string]*bucket{
		"no CORS rule":          {},
		"another origin's rule": {allowed: "https://other.example.com", methods: "PUT", headers: "Content-Type"},
		"a rule without PUT":    {allowed: consoleOrigin, methods: "GET, HEAD", headers: "Content-Type"},
		"a rule without header": {allowed: consoleOrigin, methods: "PUT"},
	} {
		err := upload(t, b, consoleOrigin)
		if err == nil || !strings.Contains(err.Error(), "preflight") {
			t.Errorf("%s: want the preflight refused, got %v", name, err)
		}
		if b.stored != "" {
			t.Errorf("%s: the file was sent after a refused preflight", name)
		}
	}
}

func TestAnOpenBucketIsNotTakenForOneThatRefusesAStranger(t *testing.T) {
	server := httptest.NewServer(&bucket{allowed: "*", methods: "PUT", headers: "*"})
	defer server.Close()
	if err := PreflightUpload(context.Background(), server.Client(), server.URL, "https://stranger.example"); err != nil {
		t.Errorf("a bucket open to every origin was reported as refusing one: %v", err)
	}
}
