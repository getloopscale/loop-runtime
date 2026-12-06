// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"strings"
	"testing"
)

func validEnv(key string) string {
	return map[string]string{
		"AWS_ROLE_ARN":                "arn:aws:iam::000000000000:role/loop-runtime-staging-cell-0-registry-token",
		"AWS_WEB_IDENTITY_TOKEN_FILE": "/var/run/secrets/eks.amazonaws.com/serviceaccount/token",
		"AWS_REGION":                  "us-east-1",
	}[key]
}

func TestLoadConfig_ReadsIRSAAndFlags(t *testing.T) {
	cfg, err := loadConfig([]string{"--repository-prefix=loop-runtime-tenants", "--registry-host=172.29.0.1:9597"}, validEnv)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.scope.AccountID != "000000000000" || cfg.scope.Region != "us-east-1" || cfg.scope.RepositoryPrefix != "loop-runtime-tenants" {
		t.Errorf("scope = %+v", cfg.scope)
	}
	if cfg.secretName != "tenant-registry-token" || cfg.registryHost != "172.29.0.1:9597" {
		t.Errorf("secret %q host %q", cfg.secretName, cfg.registryHost)
	}
	if !cfg.leaderElect {
		t.Error("leader election is off by default")
	}
}

// Without IRSA the minter cannot mint anything; it refuses to start instead of running and
// failing every reconcile.
func TestLoadConfig_RefusesToStartWithoutIRSAOrAPrefix(t *testing.T) {
	for name, tc := range map[string]struct {
		args    []string
		missing string
	}{
		"no role":         {[]string{"--repository-prefix=loop-runtime-tenants"}, "AWS_ROLE_ARN"},
		"no token file":   {[]string{"--repository-prefix=loop-runtime-tenants"}, "AWS_WEB_IDENTITY_TOKEN_FILE"},
		"no region":       {[]string{"--repository-prefix=loop-runtime-tenants"}, "AWS_REGION"},
		"no prefix":       {nil, ""},
		"wildcard prefix": {[]string{"--repository-prefix=*"}, ""},
	} {
		env := func(key string) string {
			if key == tc.missing {
				return ""
			}
			return validEnv(key)
		}
		_, err := loadConfig(tc.args, env)
		if err == nil {
			t.Errorf("%s: loadConfig accepted it", name)
			continue
		}
		if tc.missing != "" && !strings.Contains(err.Error(), tc.missing) {
			t.Errorf("%s: error %q does not name %s", name, err, tc.missing)
		}
		if tc.missing != "" && !errors.Is(err, errMissingSetting) {
			t.Errorf("%s: error %v is not errMissingSetting", name, err)
		}
	}
}
