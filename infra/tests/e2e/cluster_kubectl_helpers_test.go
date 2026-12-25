// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Shared kubectl helpers for E2E tests that exercise the mgmt, build, and
// workload (runtime) clusters. LOOP_RUNTIME_TEST_ENV selects the resolver, so
// every journey reaches a cluster through one place instead of hardcoding
// `kubectl --context k3d-loop-runtime-core`.
//
// Pattern mirrors `seed.kubectlArgs` so the same convention applies
// across the suite (seed binary, helpers, journey tests).
package e2e

import (
	"fmt"
	"os"
	"os/exec"
)

// ClusterRole identifies which of the 3 LoopRuntime clusters a kubectl call
// targets.
type ClusterRole int

const (
	ClusterMgmt ClusterRole = iota
	ClusterBuild
	ClusterWorkload
)

// localContextFor returns the k3d context name per cluster role.
func localContextFor(role ClusterRole) string {
	switch role {
	case ClusterBuild:
		return buildKubeContext
	case ClusterWorkload:
		return workloadKubeContext
	default:
		return mgmtKubeContext
	}
}

// clusterKubectlArgs returns the base kubectl argv for the given cluster
// role. Resolution by LOOP_RUNTIME_TEST_ENV:
//  1. k3d or unset: local k3d contexts (default)
//  2. prod: stub (per ADR-2026-05-20-D5)
//  3. anything else, including the retired "drill": refused, so a run never
//     falls through to the local contexts by accident
//
// The resolver panics rather than calling log.Fatalf: os.Exit would end the
// test process, and the hermetic unit tests recover the panic to assert it.
//
// Example:
//
//	base := clusterKubectlArgs(ClusterMgmt)
//	cmd := exec.Command(base[0], append(base[1:], "get", "ns")...)
func clusterKubectlArgs(role ClusterRole) []string {
	switch testEnv := os.Getenv("LOOP_RUNTIME_TEST_ENV"); testEnv {
	case "", "k3d":
		return []string{"kubectl", "--context", localContextFor(role)}
	case "prod":
		panic("[cluster_kubectl_helpers] LOOP_RUNTIME_TEST_ENV=prod not yet supported — operator action: implement prod kubeconfig resolver per ADR D5")
	default:
		panic(fmt.Sprintf("[cluster_kubectl_helpers] LOOP_RUNTIME_TEST_ENV=%q is not supported: use k3d (or leave it unset) or prod", testEnv))
	}
}

// kubectlForCluster builds an *exec.Cmd targeting the given cluster role,
// appending the caller-provided kubectl args.
func kubectlForCluster(role ClusterRole, args ...string) *exec.Cmd {
	base := clusterKubectlArgs(role)
	all := append(base[1:], args...)
	return exec.Command(base[0], all...)
}
