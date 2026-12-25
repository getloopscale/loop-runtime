// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Hermetic unit tests for clusterKubectlArgs: they exercise the resolver
// without touching real clusters.

package e2e

import (
	"os"
	"strings"
	"testing"
)

// withEnv temporarily sets env vars for a test and restores them on cleanup.
// Restores even on panic via t.Cleanup so a failing assert doesn't leak.
func withEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	saved := make(map[string]string, len(vars))
	for k := range vars {
		saved[k] = os.Getenv(k)
	}
	for k, v := range vars {
		if v == "" {
			_ = os.Unsetenv(k)
		} else {
			_ = os.Setenv(k, v)
		}
	}
	t.Cleanup(func() {
		for k, v := range saved {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	})
}

func TestClusterKubectlArgs_DefaultK3D(t *testing.T) {
	withEnv(t, map[string]string{
		"LOOP_RUNTIME_TEST_ENV": "",
	})

	args := clusterKubectlArgs(ClusterMgmt)
	if len(args) < 3 || args[0] != "kubectl" || args[1] != "--context" {
		t.Fatalf("default (k3d) should emit kubectl --context <ctx>, got %v", args)
	}
	if !strings.Contains(args[2], "k3d") && !strings.Contains(args[2], "loop-runtime-core") {
		t.Errorf("default context should target k3d mgmt, got %q", args[2])
	}
}

func TestClusterKubectlArgs_LOOP_RUNTIME_TEST_ENV_K3D_Explicit(t *testing.T) {
	withEnv(t, map[string]string{
		"LOOP_RUNTIME_TEST_ENV": "k3d",
	})

	args := clusterKubectlArgs(ClusterMgmt)
	if args[1] != "--context" {
		t.Fatalf("LOOP_RUNTIME_TEST_ENV=k3d should emit --context, got %v", args)
	}
}

// The DOKS drill environment is retired. A run that still names it must stop
// instead of falling through to the local k3d contexts.
func TestClusterKubectlArgs_RetiredDrillEnvIsRefused(t *testing.T) {
	withEnv(t, map[string]string{
		"LOOP_RUNTIME_TEST_ENV": "drill",
	})

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("LOOP_RUNTIME_TEST_ENV=drill should panic: the environment no longer exists")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panic should carry string, got %T: %v", r, r)
		}
		if !strings.Contains(msg, `"drill"`) || !strings.Contains(msg, "not supported") {
			t.Errorf("panic message should name the refused value, got %q", msg)
		}
	}()

	_ = clusterKubectlArgs(ClusterMgmt)
}

func TestClusterKubectlArgs_Prod_Stub_Panics(t *testing.T) {
	withEnv(t, map[string]string{
		"LOOP_RUNTIME_TEST_ENV": "prod",
	})

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("LOOP_RUNTIME_TEST_ENV=prod should panic (stub per ADR D5)")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panic should carry string, got %T: %v", r, r)
		}
		if !strings.Contains(msg, "prod") || !strings.Contains(msg, "ADR D5") {
			t.Errorf("panic message should reference prod + ADR D5, got %q", msg)
		}
	}()

	_ = clusterKubectlArgs(ClusterMgmt)
}

func TestClusterKubectlArgs_PerClusterRole(t *testing.T) {
	withEnv(t, map[string]string{
		"LOOP_RUNTIME_TEST_ENV": "",
	})

	cases := []struct {
		role    ClusterRole
		context string
	}{
		{ClusterMgmt, mgmtKubeContext},
		{ClusterBuild, buildKubeContext},
		{ClusterWorkload, workloadKubeContext},
	}
	for _, tc := range cases {
		args := clusterKubectlArgs(tc.role)
		if len(args) != 3 || args[1] != "--context" || args[2] != tc.context {
			t.Errorf("role %d: expected kubectl --context %s, got %v", tc.role, tc.context, args)
		}
	}
}
