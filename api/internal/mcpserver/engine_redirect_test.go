// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A redirect from the API must not carry the service secret and the signed identity to
// another host: Go copies custom headers to the redirect target.
func TestEngineDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
	}))
	t.Cleanup(other.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(api.Close)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(api.URL, "service-secret", priv, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := e.Do(context.Background(), testPrincipal, engineRequest{Method: http.MethodGet, Path: "/api/v1/projects"})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.Status != http.StatusFound {
		t.Errorf("Do answered %d, want the 302 itself", resp.Status)
	}
	stream, err := e.Stream(context.Background(), testPrincipal, engineRequest{Path: "/api/v1/projects/web/logs/stream"}, func(string) bool { return true })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if stream.Status != http.StatusFound {
		t.Errorf("Stream answered %d, want the 302 itself", stream.Status)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("the redirect target received %d requests carrying the service credentials", n)
	}
}
