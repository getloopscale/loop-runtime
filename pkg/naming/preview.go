// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package naming

import (
	"fmt"
)

// PreviewEnvName returns the canonical synthetic environment label used
// when submitting a build for a per-PR preview. Distinguishes preview
// builds from normal staging/production builds at the env-name layer.
//
// Format: "preview-pr-{N}". Used together with pkg/naming.IsPreviewEnv
// to detect preview envs in the build-complete path and route them
// through SetPreviewDesired (instead of SetDesired) for env_targets
// persistence.
//
// T2.5 of plan 2026-06-11-code-review-remediation v1.2 — extracted from
// the in-line literal at api/internal/services/preview_service.go
// (previewEnvName) so the canonical formula lives at a single source
// of truth alongside pkg/naming.Namespace + pkg/naming.IsPreviewEnv.
func PreviewEnvName(prNumber int) string {
	return fmt.Sprintf("preview-pr-%d", prNumber)
}

// PreviewSubdomain returns the canonical hostname label that addresses
// a preview environment over the wildcard public domain.
//
// J-23 wildcard convention (sponsor verbatim 2026-06-07 "Continuar com
// wildcard CF + Caddy wildcard block agora"): the label mirrors the
// IngressRoute Host emitted by appHostname() so the public wildcard
// proxied by Caddy reverse-proxies cleanly to Traefik on the workload
// cluster.
//
// With an entry app it is AppSubdomain(tenant, project, entryApp, "preview-pr-{N}"),
// the host the renderer gives that app. Without one it is
// "{tenant}-{project}-preview-pr-{N}" cut to fit, then "-" and
// IdentityHash(tenant, project, "preview-pr-{N}"): three parts, so it never equals
// the name of an app (getloopscale/loop-runtime#1387).
func PreviewSubdomain(tenantID, projectID, entryApp string, prNumber int) string {
	envName := PreviewEnvName(prNumber)
	if entryApp != "" {
		return AppSubdomain(tenantID, projectID, entryApp, envName)
	}
	return IdentityName("", tenantID+"-"+projectID+"-"+envName, MaxKubernetesNameLength, tenantID, projectID, envName)
}

// PreviewURL composes the full public URL exposed to users for a
// preview environment.
//
// Shape: "https://{PreviewSubdomain}.{publicDomain}". Returns the empty
// string when publicDomain is empty so callers can detect "no preview
// URL configured" without parsing the result.
//
// publicDomain is the operator-configured wildcard root (e.g.
// `preview-dev.getloopscale.app` for the dev-public env). Callers in
// PreviewService resolve it from PreviewPublicDomain with fallback to
// the legacy BaseDomain — that resolution stays at the call site
// because it is a service-wiring concern, not a naming concern.
//
// T2.5 of plan 2026-06-11-code-review-remediation v1.2.
func PreviewURL(tenantID, projectID, entryApp, publicDomain string, prNumber int) string {
	if publicDomain == "" {
		return ""
	}
	return fmt.Sprintf("https://%s.%s",
		PreviewSubdomain(tenantID, projectID, entryApp, prNumber),
		publicDomain,
	)
}
