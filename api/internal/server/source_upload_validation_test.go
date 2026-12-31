// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// POST /api/v1/source/upload through the chi router refuses a Git bundle with
// HTTP 400 SOURCE_ARCHIVE_REJECTED: the build runs no Git, so the only source
// it accepts is a gzip-compressed tar, and nothing is stored for a refused one.

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentshttp"
	"github.com/getloopscale/loop-runtime/api/internal/logs/logshttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocdhttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
	"github.com/getloopscale/loop-runtime/api/internal/status/statushttp"
	"github.com/getloopscale/loop-runtime/api/internal/teams/teamshttp"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/audit/audithttp"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	"github.com/getloopscale/loop-runtime/api/internal/repositories/repositorieshttp"
	"github.com/getloopscale/loop-runtime/api/internal/server"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// countingObjects counts what the route stored.
type countingObjects struct{ uploads int }

func (c *countingObjects) Upload(_ context.Context, _, _ string, data io.Reader) error {
	_, _ = io.Copy(io.Discard, data)
	c.uploads++
	return nil
}

// emptySourceArchives records nothing and resolves nothing.
type emptySourceArchives struct{}

func (x emptySourceArchives) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (emptySourceArchives) recordArchive(context.Context, string, string, sourcearchive.Record) error {
	return errors.New("unexpected record of a refused upload")
}

func (emptySourceArchives) Lookup(context.Context, string, string) (sourcearchive.Record, error) {
	return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
}

func newValidSourceUploadReq(t *testing.T, projectName string) *http.Request {
	t.Helper()
	_ = projectName // hardcoded "services-bundle" downstream — irrelevant to T1.2 wire test
	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)

	servicesJSON := `{
		"version": 1,
		"services": [
			{
				"name": "agent",
				"runtime": "python",
				"port": 8001,
				"proxy": "/api/agent",
				"dev": "uvicorn main:app",
				"start": "uvicorn main:app --workers 4",
				"healthcheck": "/health",
				"cors": false,
				"passSetCookie": false
			}
		]
	}`
	if err := w.WriteField("services_json", servicesJSON); err != nil {
		t.Fatal(err)
	}
	part, err := w.CreateFormFile("bundle", "bundle.git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("PACK fake bundle bytes")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer test-token")
	return req
}

func TestSourceUpload_GitBundleIsRejected_Returns400(t *testing.T) {
	objects := &countingObjects{}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	cfg := server.Config{
		Port:                 "0",
		Logger:               logger,
		DB:                   &stubDBHealthChecker{},
		TokenValidator:       &stubTokenValidator{},
		MemberStore:          &stubMemberStore{},
		ProjectStore:         &stubProjectStore{},
		TenantCRMgr:          &stubTenantCRManager{},
		ObjectUploader:       objects,
		SourceArchives:       emptySourceArchives{},
		EventStore:           &stubEventStore{},
		BuildStoreReader:     &stubBuildReader{},
		BootstrapStore:       &stubBootstrapStore{},
		BootstrapSecret:      "test-bootstrap-secret",
		BuildHandler:         buildshttp.NewBuildHandler(nil, logger),
		LogsHandler:          logshttp.NewLogsHandler(nil, nil),
		RollbackHandler:      rollbackhttp.NewRollbackHandler(nil, nil, "test.local"),
		StatusHandler:        statushttp.NewStatusHandler(nil, nil, nil, "test.local", "", ""),
		BuildListHandler:     buildshttp.NewBuildListHandler(nil),
		EnvironmentHandler:   environmentshttp.NewEnvironmentHandler(nil),
		TeamHandler:          teamshttp.NewTeamHandler(nil),
		DomainHandler:        domainshttp.NewDomainHandler(nil, nil, nil, "test.local"),
		RepositoryHandler:    repositorieshttp.NewRepositoryHandler(nil),
		AuditHandler:         audithttp.NewAuditHandler(nil),
		ArgoCallbackHandler:  argocdhttp.NewArgoCallbackHandler(&stubReleaseActivator{}, logger, "test-secret"),
		LogStreamHandler:     logshttp.NewLogStreamHandler(nil, nil, logshttp.LogStreamHandlerOpts{}),
		GitHubWebhookHandler: &stubGitHubWebhookHandler{},
		TenantDeletionStore:  &stubTenantDeletionStore{},
		Guards:               server.RouteGuards{IdempotencyStore: &stubIdempotencyStore{}},
		Admin:                server.AdminConfig{APIEnabled: true, Evictor: &stubTenantEvictor{}},
	}
	cfg.TenantDeletionGracePeriod = 24 * time.Hour

	router := server.NewRouter(cfg)
	req := newValidSourceUploadReq(t, "proj")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 (SOURCE_ARCHIVE_REJECTED), got %d body=%s", rec.Code, rec.Body.String())
	}
	if objects.uploads != 0 {
		t.Fatalf("a refused Git bundle stored %d objects", objects.uploads)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body is not JSON: %v", err)
	}
	code, _ := body["code"].(string)
	if code != "SOURCE_ARCHIVE_REJECTED" {
		t.Errorf("expected code SOURCE_ARCHIVE_REJECTED, got %q (body=%v)", code, body)
	}
}
