// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
)

// An install with no build cluster and no cell (prod-host, #1912) says so with
// LOOP_RUNTIME_DELIVERY_PLANE=none. Every other install, staging, preprod and production on
// AWS among them, sets nothing and keeps the cells: the builds, the registry, the object store
// and the Argo callback stay required there.

// productionWithoutDelivery is a production process with what an install without a
// delivery plane still has: a database, an encryption key, CORS and the issuer settings.
// It has no tenant registry, no object store and no Argo callback secret.
func productionWithoutDelivery(t *testing.T) {
	t.Helper()
	clearIRSARole(t)
	t.Setenv("LOOP_RUNTIME_ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://loop_runtime_api@db:5432/loop_runtime?sslmode=verify-full")
	t.Setenv("LOOP_RUNTIME_SECRET_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv("CORS_ALLOWED_ORIGIN", "https://app.example.com")
	t.Setenv("LOOP_RUNTIME_CLUSTER_ISSUER", "letsencrypt-prod")
	t.Setenv("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS", "cell")
	t.Setenv("LOOP_RUNTIME_BOOTSTRAP_SECRET", "bootstrap-secret-of-this-install")
	t.Setenv("REGISTRY_URL", "")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "")
}

func TestLoad_AnInstallThatNamesNoDeliveryPlaneHasCells(t *testing.T) {
	t.Setenv(DeliveryPlaneEnv, "")

	cfg := Load()

	if cfg.DeliveryPlane != DeliveryPlaneCells {
		t.Errorf("DeliveryPlane = %q, want %q when %s is unset", cfg.DeliveryPlane, DeliveryPlaneCells, DeliveryPlaneEnv)
	}
	if !cfg.HasDeliveryPlane() {
		t.Error("HasDeliveryPlane() = false, want true when the install names no delivery plane")
	}
}

func TestLoad_NoneTurnsTheDeliveryPlaneOff(t *testing.T) {
	t.Setenv(DeliveryPlaneEnv, "none")

	cfg := Load()

	if cfg.DeliveryPlane != DeliveryPlaneNone || cfg.HasDeliveryPlane() {
		t.Errorf("DeliveryPlane = %q, HasDeliveryPlane() = %v; want %q and false", cfg.DeliveryPlane, cfg.HasDeliveryPlane(), DeliveryPlaneNone)
	}
}

func TestLoad_AnUnknownDeliveryPlaneIsRefused(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_ENV", "development")
	t.Setenv(DeliveryPlaneEnv, "off")

	err := Load().Validate()

	if err == nil || !strings.Contains(err.Error(), DeliveryPlaneEnv) {
		t.Fatalf("Validate() = %v, want a refusal naming %s", err, DeliveryPlaneEnv)
	}
}

// The zero Config is the cells install: a caller that builds a Config by hand (the tests of
// other packages) gets the delivery plane, never a silent install without one.
func TestConfig_TheZeroValueHasADeliveryPlane(t *testing.T) {
	if !(Config{}).HasDeliveryPlane() {
		t.Error("Config{}.HasDeliveryPlane() = false, want true")
	}
}

func TestValidate_ProductionWithCellsStillRequiresTheTenantRegistry(t *testing.T) {
	productionWithoutDelivery(t)
	t.Setenv(DeliveryPlaneEnv, "")

	err := Load().Validate()

	if err == nil {
		t.Fatal("Validate() = nil, want a refusal: a production install with cells has no tenant registry")
	}
	if !strings.Contains(err.Error(), "REGISTRY_URL") {
		t.Errorf("Validate() = %v, want the REGISTRY_URL refusal", err)
	}
}

func TestValidate_ProductionWithoutADeliveryPlaneNeedsNoRegistryObjectStoreOrCallback(t *testing.T) {
	productionWithoutDelivery(t)
	t.Setenv(DeliveryPlaneEnv, "none")
	// No object store key and no IRSA role: Load falls back to the development MinIO key,
	// which production refuses for an install that stores sources.
	t.Setenv("MINIO_ACCESS_KEY", "")
	t.Setenv("MINIO_SECRET_KEY", "")

	if err := Load().Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil: an install without a delivery plane runs no build, stores no source and has no Argo", err)
	}
}

func TestValidate_ProductionWithCellsStillRequiresTheArgoCallbackSecret(t *testing.T) {
	productionWithoutDelivery(t)
	t.Setenv(DeliveryPlaneEnv, "cells")
	t.Setenv("REGISTRY_URL", "registry.example.com/tenants")

	err := Load().Validate()

	if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_ARGO_CALLBACK_SECRET") {
		t.Fatalf("Validate() = %v, want the LOOP_RUNTIME_ARGO_CALLBACK_SECRET refusal", err)
	}
}

func TestValidate_ProductionWithCellsStillRequiresObjectStoreCredentials(t *testing.T) {
	productionWithoutDelivery(t)
	t.Setenv(DeliveryPlaneEnv, "cells")
	t.Setenv("REGISTRY_URL", "registry.example.com/tenants")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "callback-secret-of-this-install")
	t.Setenv("MINIO_ACCESS_KEY", "")
	t.Setenv("MINIO_SECRET_KEY", "")

	err := Load().Validate()

	if err == nil || !strings.Contains(err.Error(), "MINIO_ACCESS_KEY") {
		t.Fatalf("Validate() = %v, want the refusal of the development object store key", err)
	}
}
