// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package constants

// Well-known ports used in NetworkPolicy egress rules.
// Defined as int32 for direct use with intstr.FromInt32().
const (
	PortDNS         int32 = 53
	PortHTTP        int32 = 80
	PortHTTPS       int32 = 443
	PortRegistryDev int32 = 5000
	PortKubeAPI     int32 = 6443
	PortMinIO       int32 = 9000
)

// --- Namespace Labels for NetworkPolicy selectors ---

const (
	// KubeMetadataNameLabel is the standard Kubernetes label for namespace names.
	KubeMetadataNameLabel = "kubernetes.io/metadata.name"

	// NamespaceKubeSystem is the kube-system namespace name.
	NamespaceKubeSystem = "kube-system"

	// NamespaceDefault is the default namespace name.
	NamespaceDefault = "default"

	// NamespacePlatformSystem is the LoopRuntime platform system namespace.
	NamespacePlatformSystem = "loop-runtime-system"

	// NamespaceTenantDatabases holds the clusters of customer databases and their
	// DatabaseRestores (infra/helmfile core, tenantPostgres).
	NamespaceTenantDatabases = "loop-runtime-tenant-databases"

	// NamespaceIngress is the namespace where Traefik runs.
	// LoopRuntime's helmfile (`infra/helmfile/{mgmt,runtime}.helmfile.yaml.gotmpl`)
	// installs Traefik in `traefik` for ALL environments (dev, prod,
	// standalone-multi) — see lines 88 (runtime) and 135 (mgmt). The
	// operator-generated `allow-ingress-traefik` NetworkPolicy MUST allow
	// traffic from this namespace; otherwise Traefik can't reach tenant
	// pods → HTTP 502 in any deploy. Discovered live during
	// CHG-2026-04-29-DOGFOOD-FB Phase 1: api pod Running 1/1 + cert ready
	// + endpoints valid, but Traefik logged repeated 502s and "subset not
	// found" because the deny-all + allow-ingress-from-loop-runtime-system policy
	// silently dropped traffic from the real Traefik namespace. Affects
	// production identically — DOKS CNI may or may not enforce, but the
	// guarantee should not depend on CNI choice.
	NamespaceIngress = "traefik"
)

// --- Build Resource Defaults ---
// Default resource limits for build namespaces and LimitRanges.
// These are string representations of Kubernetes resource quantities.

const (
	BuildQuotaRequestsCPU    = "4"
	BuildQuotaRequestsMemory = "8Gi"
	BuildQuotaLimitsCPU      = "8"
	BuildQuotaLimitsMemory   = "16Gi"

	BuildLimitDefaultCPU           = "500m"
	BuildLimitDefaultMemory        = "512Mi"
	BuildLimitDefaultRequestCPU    = "100m"
	BuildLimitDefaultRequestMemory = "128Mi"

	// TenantLimitRange defaults (used for environment namespaces)
	TenantLimitDefaultCPU           = "500m"
	TenantLimitDefaultMemory        = "512Mi"
	TenantLimitDefaultRequestCPU    = "100m"
	TenantLimitDefaultRequestMemory = "128Mi"

	// Ephemeral storage defaults for every container in tenant and build namespaces that
	// does not declare its own (getloopscale/loop-runtime#671). The same values as the
	// app pods the API renders (api/internal/manifests AppEphemeralStorageLimit and
	// AppEphemeralStorageRequest): without a declaration the kubelet never bounds a
	// container's disk and the quota does not count it.
	TenantLimitDefaultEphemeralStorage        = "1Gi"
	TenantLimitDefaultRequestEphemeralStorage = "64Mi"

	// Ephemeral storage of a tenant's build namespace (getloopscale/loop-runtime#671).
	// The BuildKit and Syft steps declare 1Gi requested and 10Gi limit each
	// (api/internal/builds/argo BuildKitEphemeralStorage*). A tenant runs at most 3 builds
	// at a time (MAX_CONCURRENT_BUILDS_PER_TENANT) and a workflow at most 4 steps at a
	// time (its parallelism), so 12 such pods, each with Argo's own containers at the
	// LimitRange default: 12 x (1Gi + 2 x 64Mi) requested and 12 x (10Gi + 2 x 1Gi) limit.
	BuildQuotaRequestsEphemeralStorage = "14Gi"
	BuildQuotaLimitsEphemeralStorage   = "144Gi"
)
