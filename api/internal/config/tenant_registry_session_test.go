// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/buildlimits"
)

func ecrConfig() Config {
	return Config{
		Env: "development", ClusterIssuer: "test-issuer", CustomDomainTLS: "cell",
		TenantRegistryECR:                true,
		TenantRegistryRoleARN:            "arn:aws:iam::123456789012:role/loop-runtime-staging-tenant-registry",
		TenantRegistrySessionSeconds:     3600,
		TenantRegistryUntaggedExpireDays: 7,
		TenantRegistryKeepTaggedCount:    10,
	}
}

// With an ECR tenant registry the API acts on tenant repositories only through sessions of
// the tenant-registry role, so the role is required.
func TestValidate_AnECRTenantRegistryNeedsTheTenantRegistryRole(t *testing.T) {
	cfg := ecrConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a complete configuration was refused: %v", err)
	}
	cfg.TenantRegistryRoleARN = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN") {
		t.Errorf("err = %v, want one naming LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN", err)
	}
}

// The API refuses to start when a build's push credential could expire before the build's
// deadline: the session must outlast the deadline plus the margin a credential is minted with.
func TestValidate_TheSessionMustOutlastTheBuildDeadline(t *testing.T) {
	cfg := ecrConfig()
	// A fresh session must last longer than what a push credential asks of it
	// (tenantregistry.Sessions.Credentials refuses need >= duration).
	cfg.TenantRegistrySessionSeconds = int((buildlimits.StepDeadline+buildlimits.CredentialMargin)/time.Second) + 1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a session one second longer than the deadline and the margin was refused: %v", err)
	}
	cfg.TenantRegistrySessionSeconds--
	err := cfg.Validate()
	if err == nil {
		t.Fatal("a session exactly as long as the build deadline and the margin was accepted; no push credential could be minted from it")
	}
	for _, want := range []string{"LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS", "30m0s", "10m0s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to name %s", err, want)
		}
	}
}

func TestLoad_ReadsTheTenantRegistrySession(t *testing.T) {
	if got := Load().TenantRegistrySessionSeconds; got != 3600 {
		t.Errorf("default session = %ds, want 3600", got)
	}
	t.Setenv("LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN", "arn:aws:iam::123456789012:role/r")
	t.Setenv("LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS", "2700")
	t.Setenv("LOOP_RUNTIME_TENANT_REGISTRY_KMS_KEY_ARN", "arn:aws:kms:us-east-1:123456789012:key/k")
	cfg := Load()
	if cfg.TenantRegistryRoleARN != "arn:aws:iam::123456789012:role/r" || cfg.TenantRegistrySessionSeconds != 2700 || cfg.TenantRegistryKMSKeyARN != "arn:aws:kms:us-east-1:123456789012:key/k" {
		t.Errorf("Load() = role %q, session %d, key %q", cfg.TenantRegistryRoleARN, cfg.TenantRegistrySessionSeconds, cfg.TenantRegistryKMSKeyARN)
	}
}

// The lifecycle the API puts on every tenant repository it creates keeps at least one day of
// untagged images and at least one tagged image; ECR refuses a rule with a count below 1.
func TestValidate_TheTenantRepositoryLifecycleCountsAtLeastOne(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"LOOP_RUNTIME_TENANT_REGISTRY_UNTAGGED_EXPIRE_DAYS": func(c *Config) { c.TenantRegistryUntaggedExpireDays = 0 },
		"LOOP_RUNTIME_TENANT_REGISTRY_KEEP_TAGGED_COUNT":    func(c *Config) { c.TenantRegistryKeepTaggedCount = 0 },
	} {
		cfg := ecrConfig()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want one naming %s", err, name)
		}
	}
}

func TestLoad_ReadsTheTenantRepositoryLifecycleAndTheStaticRegistryConfig(t *testing.T) {
	cfg := Load()
	if cfg.TenantRegistryUntaggedExpireDays != 7 || cfg.TenantRegistryKeepTaggedCount != 10 || cfg.BuildRegistryConfig != "" {
		t.Errorf("defaults = %d days, %d images, config %q", cfg.TenantRegistryUntaggedExpireDays, cfg.TenantRegistryKeepTaggedCount, cfg.BuildRegistryConfig)
	}
	t.Setenv("LOOP_RUNTIME_TENANT_REGISTRY_UNTAGGED_EXPIRE_DAYS", "3")
	t.Setenv("LOOP_RUNTIME_TENANT_REGISTRY_KEEP_TAGGED_COUNT", "20")
	t.Setenv("LOOP_RUNTIME_BUILD_REGISTRY_CONFIG", `{"auths":{}}`)
	cfg = Load()
	if cfg.TenantRegistryUntaggedExpireDays != 3 || cfg.TenantRegistryKeepTaggedCount != 20 || cfg.BuildRegistryConfig != `{"auths":{}}` {
		t.Errorf("Load() = %d days, %d images, config %q", cfg.TenantRegistryUntaggedExpireDays, cfg.TenantRegistryKeepTaggedCount, cfg.BuildRegistryConfig)
	}
}

// The API assumes the tenant-registry role from its own role session, which is role chaining:
// AWS caps such a session at one hour, whatever the role allows
// (https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html, DurationSeconds).
func TestValidate_TheSessionFitsRoleChaining(t *testing.T) {
	cfg := ecrConfig()
	cfg.TenantRegistrySessionSeconds = 3600
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a one hour session was refused: %v", err)
	}
	cfg.TenantRegistrySessionSeconds = 3601
	if err := cfg.Validate(); err == nil {
		t.Fatal("a session longer than role chaining allows was accepted")
	}
}
