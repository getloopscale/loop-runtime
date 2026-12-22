// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

// ---------------------------------------------------------------------------
// Image versions — single source of truth for all build container images.
// Update ONE constant to bump the version across all language strategies.
// ---------------------------------------------------------------------------

const (
	// Canonical 2026-06-16: Node 22.12.0 LTS is the minimum supported by
	// `loopzerokit` (LoopZeroKit's package preflight rejects Node < 22.12 with
	// "requires Node >= 22.12.0" because it uses AsyncLocalStorage + native
	// fetch + structured WHATWG streams optimizations that depend on Node 22
	// internals — older Node versions silently miscompile SSR streaming and
	// NODE_MODULE_VERSION mismatch breaks native bindings). Bumping to 22.12
	// to match the canonical LoopZeroKit framework requirement.
	// Canonical 2026-06-16: node:22.12.0 (full Debian bookworm) for glibc
	// compatibility with rollup native binaries (Alpine + musl breaks them
	// per npm bug #4828). Every `set -<flags>o pipefail` form — the one
	// shellgen.SetE emits and the ones scripts.go writes by hand — is sanitised
	// in wrapWithLoopRuntimeMarkers (loop_runtime_log.go) to run under /bin/sh -> dash on Debian.
	//
	// The previous statement covered only shellgen.SetE's literal form, and was
	// therefore false: scripts.go writes `set -uo pipefail` without the `e`, that
	// form escaped the sanitiser, and under dash the illegal option KILLS the
	// shell on line 1 with status 2. It stayed invisible while the status died in
	// the tee pipe (B-153).
	imageNode     = "node:22.12.0"
	imageGolang   = "golang:1.22-alpine"
	imagePython   = "python:3.12-alpine"
	imageAlpine   = "alpine:3.21.3"
	imageRuby     = "ruby:3.3-alpine"
	imageBuildKit = "moby/buildkit:v0.18.2-rootless"
	imageAWSCLI   = "amazon/aws-cli:2.22.35"

	// loop-runtime-cosign-signer: Pre-built Alpine image with cosign binary baked in.
	// SEC-006: No runtime downloads — cosign is checksum-verified at image build time.
	// Built from: infra/images/cosign-signer/Dockerfile — CI builds via build-images.yml.
	imageCosignSigner = "registry.digitalocean.com/loop-runtime-system/loop-runtime-cosign-signer:v0.1.0"

	// loop-runtime-syft-scanner: Pre-built Alpine image with syft binary baked in.
	// SEC-006: No runtime downloads — syft is checksum-verified at image build time.
	// Built from: infra/images/syft-scanner/Dockerfile — CI builds via build-images.yml.
	// Sprint 6 / T0.2 — used by sbom-{app} step to generate CycloneDX SBOMs.
	imageSyftScanner = "registry.digitalocean.com/loop-runtime-system/loop-runtime-syft-scanner:v0.1.0"
	// T4.1 (plan simplify-deploy-loopzerokit-only v2.0): imageLoopRuntimePacks +
	// imageDockerfileLint removed — loop-runtime-packs generation (T2.1) and the
	// BYO-Dockerfile lint path (T2.2) are gone. The build uses canonical
	// platform Dockerfiles generated in-process (canonical_dockerfile.go).
)

// ---------------------------------------------------------------------------
// Workflow defaults
// ---------------------------------------------------------------------------

const (
	workflowParallelism = 4
	serviceAccountName  = "loop-runtime-build-sa"
	entrypointName      = "build-pipeline"
	onExitDAGName       = "finalize"
)

// ---------------------------------------------------------------------------
// TTL values (seconds)
// ---------------------------------------------------------------------------

const (
	ttlAfterCompletion = 14400 // 4 hours — post-deploy debugging window
	ttlAfterSuccess    = 14400 // 4 hours
	ttlAfterFailure    = 86400 // 24 hours — incident investigation window
)

// ---------------------------------------------------------------------------
// Volume / Secret / Bucket names
// ---------------------------------------------------------------------------

const (
	volumeWorkspace    = "workspace"
	workspacePVCSize   = "12Gi"
	workspaceMountPath = "/workspace"
	// workspaceSourceDir is the directory of the workspace volume the clone step
	// publishes the source as (source-unpack); every other step mounts it as
	// workspaceMountPath.
	workspaceSourceDir   = "source"
	secretRegistryConfig = "buildkit-registry-config"       //nolint:gosec // G101 false positive: Secret resource NAME, not credential value
	secretMinIOCreds     = "loop-runtime-minio-credentials" //nolint:gosec // G101 false positive: Secret resource NAME, not credential value
	secretCosignKey      = "cosign-signing-key"
	cosignKeyMountPath   = "/cosign"
	// Sigstore keyless mode: workflow-level projected SA token volume + mount.
	// Mounted at /var/run/secrets/sigstore/token (Sigstore standard path).
	// Added pod-level via buildVolumes() when CosignKeyless=true.
	sigstoreTokenVolumeName = "sigstore-token"
	sigstoreTokenMountPath  = "/var/run/secrets/sigstore" //nolint:gosec // G101 filesystem PATH, not credential value
	s3BucketStaticAssets    = "loop-runtime-static-assets"
)

// ---------------------------------------------------------------------------
// BuildKit
// ---------------------------------------------------------------------------

const (
	buildkitSocketPath    = "unix:///run/user/1000/buildkitd/buildkitd.sock"
	buildkitDaemonTimeout = 60
	buildkitRegistryMount = "/home/user/.docker"
)

// ---------------------------------------------------------------------------
// Security — rootless container IDs
// ---------------------------------------------------------------------------

const rootlessUID = int64(1000)

// ---------------------------------------------------------------------------
// Labels
// ---------------------------------------------------------------------------

const (
	labelTenant      = "runtime.getloopscale.com/tenant"
	labelProject     = "runtime.getloopscale.com/project"
	labelEnvironment = "runtime.getloopscale.com/environment"
	labelBuildID     = "runtime.getloopscale.com/build-id"
	labelLanguage    = "runtime.getloopscale.com/language"

	// labelBuildContract carries buildContract on every build workflow. The
	// build-contract policy of charts/loop-runtime-build-cwts refuses a build
	// workflow whose contract is not the one the installed templates speak.
	labelBuildContract = "runtime.getloopscale.com/build-contract"
	// buildContract is the contract this API's workflows need from the build
	// templates: the source archive parameters (source-digest, source-object,
	// source-size) and the workspace under /volume/source. It must equal
	// loop-runtime-build-cwts.contract in the chart.
	buildContract = "2"
)

// Disk of the BuildKit step on the build node (getloopscale/loop-runtime#671). The
// workspace is the workflow's PVC (workspacePVCSize), but rootless BuildKit keeps its
// layer store under $HOME in the container's writable layer, on the node's disk. With a
// declared limit, a build that writes without end is evicted alone instead of filling the
// node. 10Gi is a first bound, below Heroku's build disk of about 12 GB and well within
// the staging nodes' free disk (214 GB on 2026-12-16); the build namespace quota in the
// operator (BuildQuotaLimitsEphemeralStorage) is sized from it.
const (
	BuildKitEphemeralStorageRequest = "1Gi"
	BuildKitEphemeralStorageLimit   = "10Gi"
)
