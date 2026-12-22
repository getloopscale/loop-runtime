// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package objectstore

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// multipartBucket answers ListMultipartUploads with uploads and records each
// AbortMultipartUpload, as S3 does: DELETE /bucket/key?uploadId=id.
type multipartBucket struct {
	mu       sync.Mutex
	uploads  []string // "key|uploadId|initiated RFC3339"
	aborted  []string // "key|uploadId"
	abortErr int      // status an abort answers; 0 answers 204
}

func (b *multipartBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && q.Has("uploads"):
		w.Header().Set("Content-Type", "application/xml")
		var body strings.Builder
		body.WriteString(`<ListMultipartUploadsResult><Bucket>b</Bucket><IsTruncated>false</IsTruncated>`)
		for _, u := range b.uploads {
			parts := strings.SplitN(u, "|", 3)
			fmt.Fprintf(&body, `<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>`, parts[0], parts[1], parts[2])
		}
		body.WriteString(`</ListMultipartUploadsResult>`)
		_, _ = io.WriteString(w, body.String())
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		if b.abortErr != 0 {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(b.abortErr)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
			return
		}
		b.aborted = append(b.aborted, strings.TrimPrefix(r.URL.Path, "/sources/")+"|"+q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

func TestAbortUploadsAbortsOnlyTheOldMatchingUploads(t *testing.T) {
	cutoff := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	old, recent := cutoff.Add(-time.Hour).Format(time.RFC3339), cutoff.Add(time.Minute).Format(time.RFC3339)
	bucket := &multipartBucket{uploads: []string{
		"t/source/a.tar.gz|u1|" + old,
		"t/source/b.tar.gz|u2|" + recent,
		"t/cache/c|u3|" + old,
	}}
	srv := httptest.NewServer(bucket)
	defer srv.Close()

	n, err := newStore(t, srv.URL, "SECRET").AbortUploads(context.Background(), "sources", cutoff,
		func(key string) bool { return strings.Contains(key, "/source/") })

	if err != nil || n != 1 {
		t.Fatalf("AbortUploads = %d, %v; want 1 aborted", n, err)
	}
	if len(bucket.aborted) != 1 || bucket.aborted[0] != "t/source/a.tar.gz|u1" {
		t.Fatalf("aborted %q, want only upload u1 of t/source/a.tar.gz", bucket.aborted)
	}
}

func TestAbortUploadsReturnsARefusedAbort(t *testing.T) {
	cutoff := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	bucket := &multipartBucket{
		uploads:  []string{"t/source/a.tar.gz|u1|" + cutoff.Add(-time.Hour).Format(time.RFC3339)},
		abortErr: http.StatusForbidden,
	}
	srv := httptest.NewServer(bucket)
	defer srv.Close()

	n, err := newStore(t, srv.URL, "SECRET").AbortUploads(context.Background(), "sources", cutoff, func(string) bool { return true })

	if err == nil || n != 0 || !strings.Contains(err.Error(), "u1") {
		t.Fatalf("AbortUploads = %d, %v; want the refused abort of u1 returned", n, err)
	}
}

// On Amazon S3 the bucket's lifecycle rule aborts abandoned uploads, and the
// API's role may not list them: the store sends no request.
func TestAbortUploadsSendsNothingToAmazonS3(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKID")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRET")
	store, err := NewAWSS3Store(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	n, err := store.AbortUploads(context.Background(), "sources", time.Now(), func(string) bool { return true })

	if err != nil || n != 0 || requests != 0 {
		t.Fatalf("AbortUploads = %d, %v after %d requests; want nothing sent", n, err, requests)
	}
}
