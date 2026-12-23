// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package objectstore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A cache restore treats a missing object as a miss and any other failure as
// an error worth a log line, so the two must be told apart.
func TestIsNotFoundTellsAMissingObjectFromAFailure(t *testing.T) {
	status := http.StatusNotFound
	body := `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`
	bucketStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && (r.URL.Path == "/builds/" || r.URL.Path == "/builds") {
			w.WriteHeader(bucketStatus)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()
	s, err := NewS3Store(srv.URL, "ak", "sk")
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Open(context.Background(), "builds", "missing.tar.gz")
	if !IsNotFound(err) {
		t.Fatalf("a missing object must be not found, got %v", err)
	}

	status = http.StatusForbidden
	body = `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	_, err = s.Open(context.Background(), "builds", "denied.tar.gz")
	if err == nil || IsNotFound(err) {
		t.Fatalf("access denied must be an error and not a miss, got %v", err)
	}
	// A missing bucket is a store that is not set up, not a cache miss: the restore
	// must say so instead of building without the cache in silence.
	status, bucketStatus = http.StatusNotFound, http.StatusNotFound
	body = `<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`
	_, err = s.Open(context.Background(), "builds", "any.tar.gz")
	if err == nil || IsNotFound(err) {
		t.Fatalf("a missing bucket must be an error and not a missing object, got %v", err)
	}
	// A bucket check that fails leaves the miss unconfirmed: that is a failure too.
	bucketStatus = http.StatusForbidden
	body = `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`
	_, err = s.Open(context.Background(), "builds", "maybe.tar.gz")
	if err == nil || IsNotFound(err) {
		t.Fatalf("a failed bucket check must be an error and not a missing object, got %v", err)
	}
	if IsNotFound(nil) || IsNotFound(errors.New("objectstore: open: connection refused")) {
		t.Fatal("nil and a transport error are not a missing object")
	}
}
