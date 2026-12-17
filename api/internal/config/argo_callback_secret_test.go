// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
)

// The Argo CD callback endpoint trusts whoever presents the callback secret. The
// development value is published in this repository, so only an explicit local
// development run may fall back to it: every other mode, and a run that names no mode
// at all, must refuse to start without a secret of its own.

func TestValidate_RefusesUnsetModeEvenWithoutOtherSettings(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_ENV", "")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "")

	err := Load().Validate()
	if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_ENV") {
		t.Fatalf("Validate with LOOP_RUNTIME_ENV unset = %v, want a refusal naming LOOP_RUNTIME_ENV", err)
	}
}

func TestValidate_RefusesPublicOrMissingCallbackSecretOutsideDevelopment(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		for name, secret := range map[string]string{
			"missing":            "",
			"development default": devDefaultArgoCallbackSecret,
		} {
			t.Run(env+"/"+name, func(t *testing.T) {
				cfg := minProdConfig(t)
				cfg.Env = env
				cfg.ArgoCallbackSecret = secret

				err := cfg.Validate()
				if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_ARGO_CALLBACK_SECRET") {
					t.Fatalf("Validate(env=%s, callback secret %s) = %v, want a refusal naming LOOP_RUNTIME_ARGO_CALLBACK_SECRET", env, name, err)
				}
			})
		}
	}
}

func TestLoad_StagingWithoutCallbackSecretDoesNotFallBackToTheDevelopmentValue(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_ENV", "staging")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "")

	if got := Load().ArgoCallbackSecret; got == devDefaultArgoCallbackSecret {
		t.Fatal("Load in staging fell back to the public development callback secret")
	}
}

func TestValidate_AcceptsOwnCallbackSecretOutsideDevelopment(t *testing.T) {
	cfg := minProdConfig(t)
	cfg.Env = "staging"
	cfg.ArgoCallbackSecret = "a-secret-of-this-environment"

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(env=staging, own callback secret) = %v, want nil", err)
	}
}

func TestLoad_ExplicitDevelopmentFallsBackToTheDevelopmentValue(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_ENV", "development")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "")

	cfg := Load()
	if cfg.ArgoCallbackSecret != devDefaultArgoCallbackSecret {
		t.Fatalf("ArgoCallbackSecret = %q, want the development value in explicit local development", cfg.ArgoCallbackSecret)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate in explicit local development = %v, want nil", err)
	}
}
