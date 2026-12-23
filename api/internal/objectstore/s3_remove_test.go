// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package objectstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The source collector removes one archive by its exact key: one DELETE of
// that object, never a listing of a prefix.
func TestRemoveDeletesExactlyTheNamedObject(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	err := newStore(t, srv.URL, "SECRET").Remove(context.Background(), "loop-runtime-builds", "tn-1/source/sha256/abc.tar.gz")

	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if method != http.MethodDelete || path != "/loop-runtime-builds/tn-1/source/sha256/abc.tar.gz" {
		t.Fatalf("request = %s %s, want DELETE of the object", method, path)
	}
}

func TestRemoveReturnsTheServerRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	}))
	defer srv.Close()

	if err := newStore(t, srv.URL, "SECRET").Remove(context.Background(), "b", "k"); err == nil {
		t.Fatal("a refused delete reported success")
	}
}
