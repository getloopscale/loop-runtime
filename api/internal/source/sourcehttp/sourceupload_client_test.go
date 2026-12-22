// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth/authtest"
	sourceroutes "github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// The load and capacity benches upload through pkg/sourceupload. It must pass
// this handler as it is, so a change of the upload contract fails here, in the
// API's own suite, and not first in a bench run.
func TestTheSharedUploadClientPassesTheRealUploadHandler(t *testing.T) {
	archives := fakeArchives{}
	handler := sourceroutes.NewSourceHandler(newFakeObjects(), archives)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.Upload(w, r.WithContext(authtest.Context("github-lucas", "acme", "owner")))
	}))
	defer srv.Close()
	services, err := sourceupload.ServicesJSON("shop", []sourceupload.Service{
		{Name: "api", Runtime: "node", Port: 3000, Start: "node index.js"},
		{Name: "jobs", Runtime: "python", Type: "worker", Port: 8000, Start: "python worker.py"},
	})
	if err != nil {
		t.Fatal(err)
	}

	sha, err := sourceupload.Upload(t.Context(), srv.Client(), srv.URL, func(*http.Request) {}, services, sourceBundle(t))

	if err != nil || sha == "" {
		t.Fatalf("Upload = %q, %v; want a commit_sha from the real handler", sha, err)
	}
	if _, ok := archives["acme/"+sha]; !ok {
		t.Fatalf("the handler recorded no archive under %s: %v", sha, archives)
	}
}
