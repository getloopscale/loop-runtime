// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// With an ECR tenant registry, a build loop without the image size cap would release
// images of any size (#681): Build refuses it.
func TestBuildRefusesAnECRRegistryWithoutTheImageSizeCap(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Build ran the build loop on ECR without the image size cap")
		}
	}()
	Build(config.Config{BaseDomain: "example.test", TenantRegistryECR: true}, Deps{WorkerPool: &db.PgxAdapter{}}, discardLogger())
}

func TestNewImageSizeCapIsNilWithoutAnECRRegistry(t *testing.T) {
	sizeCap, err := NewImageSizeCap(config.Config{}, nil, &db.PgxAdapter{}, discardLogger())
	if err != nil || sizeCap != nil {
		t.Fatalf("NewImageSizeCap = (%v, %v), want (nil, nil)", sizeCap, err)
	}
}

// On ECR the cap measures the tenant registry the build pushes to and names the
// configured upgrade address.
// It reads and deletes through tenant sessions of the clients the process opened once.
func TestNewImageSizeCapOnECRUsesTheTenantRegistry(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:sts::123456789012:assumed-role/api/s</Arn><UserId>AROA:s</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	}))
	defer sts.Close()
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example")
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
	cfg := config.Config{
		TenantRegistryECR: true, RegistryURL: "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants", BillingUpgradeURL: "https://app.example.test/billing",
		TenantRegistryRoleARN: "arn:aws:iam::123456789012:role/staging-tenant-registry", TenantRegistrySessionSeconds: 3600,
	}

	clients, err := NewTenantRegistry(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewTenantRegistry error = %v", err)
	}
	sizeCap, err := NewImageSizeCap(cfg, clients, &db.PgxAdapter{}, discardLogger())

	if err != nil {
		t.Fatalf("NewImageSizeCap error = %v", err)
	}
	got, ok := sizeCap.(*imagecheck.SizeCap)
	if !ok || got.RegistryURL != cfg.RegistryURL || got.UpgradeURL != cfg.BillingUpgradeURL || got.Limits == nil || got.RegistryFor == nil || got.RegistryFor("tn-1").API == nil {
		t.Fatalf("NewImageSizeCap = %#v, want a SizeCap on the configured registry with plan limits", sizeCap)
	}
}

// A process that skipped NewTenantRegistry on ECR is refused at startup, not at the first build.
func TestNewImageSizeCapOnECRRefusesMissingClients(t *testing.T) {
	if _, err := NewImageSizeCap(config.Config{TenantRegistryECR: true}, nil, &db.PgxAdapter{}, discardLogger()); err == nil {
		t.Fatal("NewImageSizeCap accepted an ECR registry without its clients")
	}
	if _, err := NewTenantRepositories(config.Config{TenantRegistryECR: true}, nil); err == nil {
		t.Fatal("NewTenantRepositories accepted an ECR registry without its clients")
	}
}

func TestNewTenantRegistryIsNilWithoutAnECRRegistry(t *testing.T) {
	clients, err := NewTenantRegistry(context.Background(), config.Config{})
	if err != nil || clients != nil {
		t.Fatalf("NewTenantRegistry = (%v, %v), want (nil, nil)", clients, err)
	}
}
