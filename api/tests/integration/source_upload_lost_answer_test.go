// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// The answer to an upload is lost on the wire: the handler committed it, and
// the server drops the connection before the client reads a byte. Another
// project is uploaded, and then the client sends the first upload again. The
// retry resolves to the object the lost request stored, stores nothing new,
// and the upload in between keeps its own archive.
func TestAnUploadRetriedOverHTTPAfterItsAnswerWasLostAndAnotherUploadReusesItsObject(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	const owner, acct, tenant, other = "source-lost-answer-uid", "acct-source-lost-answer", "tn-source-lost-answer-a", "tn-source-lost-answer-b"
	journeyCleanup(t, owner, acct, tenant, other)
	adapter := tenantScopedRequestPool(t, 4)
	sources := &store.PostgresSourceArchiveStore{DB: adapter}
	objects := &dirObjects{root: t.TempDir()}
	uploads := sourcehttp.NewSourceHandler(objects, sources)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := routestest.DefaultUserContext()
		user.TenantID = tenant
		r = routestest.WithAuth(r.WithContext(dbtx.WithTenantScope(r.Context(), tenant)), user)
		if requests.Add(1) > 1 {
			uploads.Upload(w, r)
			return
		}
		// The first request commits, and its answer never leaves the server.
		committed := httptest.NewRecorder()
		uploads.Upload(committed, r)
		if committed.Code != http.StatusOK {
			t.Errorf("the first upload failed on the server: %d %s", committed.Code, committed.Body.String())
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(server.Close)

	ctx := context.Background()
	upload := func(bundle []byte) (string, error) {
		return sourceupload.Upload(ctx, server.Client(), server.URL, func(*http.Request) {}, []byte(journeyServicesJSON), bundle)
	}
	project := journeyTarGz(t)
	if _, err := upload(project); err == nil {
		t.Fatal("the client read an answer the server dropped")
	}
	between, err := upload(sameSizeOtherArchive(t, len(project)))
	if err != nil {
		t.Fatalf("the upload in between: %v", err)
	}
	stored := storedObjects(t, objects)
	retried, err := upload(project)
	if err != nil {
		t.Fatalf("the retry: %v", err)
	}

	if retried == between {
		t.Fatalf("the retry and the upload in between share the reference %s", retried)
	}
	if after := storedObjects(t, objects); after != stored || after != 2 {
		t.Fatalf("objects stored: %d before the retry, %d after; want the two uploads' objects and nothing new", stored, after)
	}
	if storedKey(t, sources, tenant, retried) == storedKey(t, sources, tenant, between) {
		t.Fatal("the retry resolves to the object of the upload in between")
	}
	if requests.Load() != 3 {
		t.Fatalf("%d requests reached the server, want 3", requests.Load())
	}
}

// storedObjects counts the source objects in the directory store.
func storedObjects(t *testing.T, d *dirObjects) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(d.root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && strings.HasSuffix(path, ".tar.gz") {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}
