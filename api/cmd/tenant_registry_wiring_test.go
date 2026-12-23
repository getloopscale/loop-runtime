// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// stubCallerIdentity serves STS GetCallerIdentity and counts the calls.
func stubCallerIdentity(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:sts::123456789012:assumed-role/api/s</Arn><UserId>AROA:s</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	}))
	t.Cleanup(sts.Close)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example")
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
	return &calls
}

func ecrTenantRegistryConfig() config.Config {
	return config.Config{
		TenantRegistryECR: true, RegistryURL: "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants",
		TenantRegistryRoleARN: "arn:aws:iam::123456789012:role/staging-tenant-registry", TenantRegistrySessionSeconds: 3600,
	}
}

// Every part of the API that reaches the ECR tenant registry shares one set of clients: one
// caller identity read at startup and one session cache per tenant, so a tenant's session is
// assumed once for the build, the image checks and the cleanup instead of once per consumer.
func TestTheAPIOpensTheTenantRegistryOnce(t *testing.T) {
	calls := stubCallerIdentity(t)
	cfg := ecrTenantRegistryConfig()
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	clients := setupTenantRegistry(ctx, cfg, logger)
	if _, err := newBuildRegistry(cfg, clients); err != nil {
		t.Fatalf("build registry: %v", err)
	}
	if _, err := signedImageFinder(cfg, clients, nil); err != nil {
		t.Fatalf("signed image check: %v", err)
	}
	sizeCap := setupImageSizeCap(cfg, clients, &db.PgxAdapter{}, logger)
	repositories := setupTenantRepositories(cfg, clients, logger)
	if sizeCap == nil || repositories == nil {
		t.Fatalf("image size cap %v, repositories %v: want both on ECR", sizeCap, repositories)
	}

	if got := calls.Load(); got != 1 {
		t.Errorf("GetCallerIdentity calls = %d, want 1: each consumer opened its own tenant registry", got)
	}
}
