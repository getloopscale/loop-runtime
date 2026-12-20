// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// deletionAPI answers DELETE with 202 and the deletion, and its status as deleting until
// the polls-th read.
func deletionAPI(t *testing.T, polls int32, lastError string) (*Engine, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/engine/api/v1/projects/cap001":
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"id":"d-1","project":"cap001","state":"deleting","status_url":"/api/v1/project-deletions/d-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/engine/api/v1/project-deletions/d-1":
			if reads.Add(1) < polls {
				_, _ = fmt.Fprintf(w, `{"id":"d-1","state":"deleting","step":"tenant_environments","last_error":%q}`, lastError)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":"d-1","state":"deleted","completed_at":"2026-12-20T12:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	engine := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1")
	engine.deletionPoll = time.Millisecond
	return engine, &reads
}

// DELETE answers before the project is gone (#1011): DeleteProject returns once the
// deletion says deleted, so what runs next sees the project gone.
func TestEngine_DeleteProjectWaitsForTheDeletion(t *testing.T) {
	engine, reads := deletionAPI(t, 3, "")

	if err := engine.DeleteProject(context.Background(), "cap001"); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if reads.Load() != 3 {
		t.Errorf("read the deletion %d times, want until it said deleted (3)", reads.Load())
	}
}

// A deletion that does not finish in time is an error naming why it is still running.
func TestEngine_DeleteProjectThatDoesNotFinishSaysWhy(t *testing.T) {
	engine, _ := deletionAPI(t, 1<<30, "the cell-1 API server did not answer")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := engine.DeleteProject(ctx, "cap001")

	if err == nil || !strings.Contains(err.Error(), "cell-1 API server did not answer") || !strings.Contains(err.Error(), "tenant_environments") {
		t.Fatalf("DeleteProject = %v, want the step and the last error", err)
	}
}
