// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package audit

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
)

// A change an agent made through the platform MCP server names the MCP client in the
// audit trail, next to the user it acted for (#390).
func TestAuditLogRecordsTheClientTheChangeCameThrough(t *testing.T) {
	cases := map[string]struct {
		client string
		want   any
	}{
		"through an MCP client": {client: "mcp/c-1", want: "mcp/c-1"},
		"directly":              {client: "", want: nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var metadata map[string]any
			writer := AuditWriter(func(_, _, _, _, _, _ string, m map[string]any) { metadata = m })
			handler := AuditLog(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), writer)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			}))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
			ctx := context.WithValue(req.Context(), auth.UserContextKeyPublic(), &auth.UserContext{
				UserID: "u-1", TenantID: "tn-1", Role: "owner", Client: c.client,
			})
			handler.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
			if metadata == nil {
				t.Fatal("nothing was written to the audit trail")
			}
			if got := metadata["client"]; got != c.want {
				t.Errorf("metadata client = %#v, want %#v", got, c.want)
			}
		})
	}
}

// A change made through the signed service path names the service whose key signed it,
// so a leaked key's blast radius can be read from the audit trail (#399).
func TestAuditLogRecordsTheServiceThatSignedTheChange(t *testing.T) {
	cases := map[string]struct {
		signer string
		want   any
	}{
		"signed by the MCP server": {signer: "loop-runtime-mcp", want: "loop-runtime-mcp"},
		"not a service request":    {signer: "", want: nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var metadata map[string]any
			writer := AuditWriter(func(_, _, _, _, _, _ string, m map[string]any) { metadata = m })
			handler := AuditLog(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), writer)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			}))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
			ctx := context.WithValue(req.Context(), auth.UserContextKeyPublic(), &auth.UserContext{
				UserID: "u-1", TenantID: "tn-1", Role: "owner", Signer: c.signer,
			})
			handler.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
			if metadata == nil {
				t.Fatal("nothing was written to the audit trail")
			}
			if got := metadata["signer"]; got != c.want {
				t.Errorf("metadata signer = %#v, want %#v", got, c.want)
			}
		})
	}
}
