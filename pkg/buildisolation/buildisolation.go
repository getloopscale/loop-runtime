// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package buildisolation names what keeps a tenant's build apart from the platform: the node
// pool where tenant code runs, the label that selects its egress policy, its ServiceAccount and
// its seccomp profile. The workflow builder (api/internal/builds/argo) renders them, and the
// charts that create the pool, the policy and the profile are tested against them
// (infra/tests/charts), so both sides read the same names (#1376).
package buildisolation

const (
	// PoolLabelKey and PoolUntrusted label the nodes of the build pool. A step that runs tenant
	// code, or shares its workspace volume, selects them.
	PoolLabelKey  = "loopscale.dev/build-pool"
	PoolUntrusted = "untrusted"

	// PoolTaintKey is the NoSchedule taint of the build pool, with value PoolUntrusted. Nothing
	// of the platform tolerates it: Loki, promtail and the controllers stay off those nodes.
	PoolTaintKey = "loopscale.dev/build-pool"

	// TrustLabelKey and TrustUntrusted label the pods that run tenant code. The label selects
	// their egress policy, which reaches the internet and the registry and nothing private.
	TrustLabelKey  = "loopscale.dev/build-trust"
	TrustUntrusted = "untrusted"

	// UntrustedServiceAccount runs tenant code. It has no IAM role and no RBAC.
	UntrustedServiceAccount = "loop-runtime-build-untrusted"

	// ExecutorServiceAccount runs the Argo executor containers (init and wait) of every build
	// pod, which report step results. Main containers do not get its token.
	ExecutorServiceAccount = "loop-runtime-build-executor"

	// SeccompProfileDir is the directory, under the kubelet's seccomp root, that holds the build
	// profiles; BuildKitSeccompProfile is the image step's profile, relative to that root.
	SeccompProfileDir      = "loopscale"
	BuildKitSeccompProfile = SeccompProfileDir + "/buildkit-rootless.json"
)
