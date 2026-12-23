// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"context"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// BuildManifestAppsInput holds the parameters for building manifest app inputs.
// F-010: shared between DomainProvisioner and BuildReconcileLoop.
type BuildManifestAppsInput struct {
	RegistryURL string
	TenantID    string
	ProjectID   string
	// ProjectRef is the project's id (builds.project_ref), the level of the
	// repository path that names the project. Empty for a build whose project
	// row is gone, which renders nothing.
	ProjectRef    naming.ProjectRef
	Environment   string
	CommitSHA     string
	Apps          []db.BuildAppSpec
	DomainStore   CustomDomainQuerier // nil-safe — no custom domains when nil
	ExcludeDomain string              // optional: domain to exclude (for removeDomain flow)

	// AppDigests maps app name → sha256 digest captured by the build
	// pipeline (cosign step output, with fallback to BuildKit digest).
	// When present, the manifest renders use `ImageDigestRef` instead of
	// `ImageTag` — required by the supply-chain VAP
	// `loop-runtime-require-image-signature` which rejects mutable tag refs in
	// tenant namespaces (CHG-2026-04-29-DOGFOOD iter 8: discovered live
	// when standalone-multi pods got Forbidden by the VAP).
	// Nil/empty map → fall back to ImageTag (legacy path).
	AppDigests map[string]string
}

// BuildManifestApps constructs []manifests.AppManifestInput with custom domains attached.
// This is the single source of truth for manifest app construction, used by both the
// DomainProvisioner and the BuildReconcileLoop. Eliminates code duplication (F-010).
//
// Returns an error if any custom domain query fails — callers must treat this as fatal
// to prevent silent erasure of IngressRoutes (CODE-002).
func BuildManifestApps(ctx context.Context, input BuildManifestAppsInput) ([]manifests.AppManifestInput, error) {
	var result []manifests.AppManifestInput
	if input.ProjectRef == "" {
		return nil, fmt.Errorf("manifest_builder: the build of project %q (tenant %s) names no project id, so no repository holds its images", input.ProjectID, input.TenantID)
	}

	for _, app := range input.Apps {
		// A run is a definition a workflow starts on request: its presence in a release
		// starts nothing, so it renders no workload, Service, route or ScaledObject
		// (phase 6.1 of #1062). Every server and worker emits K8s manifests.
		if app.IsRun() {
			continue
		}

		// CHG-2026-04-29-DOGFOOD iter 8 — supply-chain VAP enforcement.
		// Mutable tags are rejected by `loop-runtime-require-image-signature` in
		// tenant namespaces. Without a digest from the build pipeline the
		// manifest would produce pods Forbidden at admission. Failing loud
		// here beats a silent admission failure later — the caller is
		// responsible for supplying the digest (build_reconcile_complete via
		// buildApps; domain_provisioner via the release's image digest).
		// There is no fallback to an image tag: the legacy paths were removed.
		dig, ok := input.AppDigests[app.Name]
		if !ok || dig == "" {
			return nil, fmt.Errorf("manifest_builder: missing image digest for app %q (tenant=%s project=%s); "+
				"the supply-chain VAP rejects tag-only references and the build pipeline must emit "+
				"the cosign digest output before manifests can be rendered",
				app.Name, input.TenantID, input.ProjectID)
		}
		imageRef := naming.ImageDigestRef(input.RegistryURL, input.TenantID, input.ProjectRef, app.Name, dig)

		var customDomains []manifests.CustomDomainInput
		if input.DomainStore != nil {
			domains, err := input.DomainStore.ListActiveByApp(ctx, input.TenantID, input.ProjectID, app.Name, input.Environment)
			if err != nil {
				return nil, fmt.Errorf("custom domain query failed for app %s: %w", app.Name, err)
			}
			for _, d := range domains {
				if d.Domain == input.ExcludeDomain {
					continue
				}
				customDomains = append(customDomains, manifests.CustomDomainInput{
					Domain:    d.Domain,
					ID:        d.ID,
					CFManaged: d.IsCFManaged(),
				})
			}
		}

		mi := manifests.AppManifestInput{
			Name:          app.Name,
			Type:          app.Type,
			Port:          app.Port,
			HealthPath:    app.HealthPath,
			ImageRef:      imageRef,
			Secrets:       app.Secrets,
			Replicas:      app.Replicas,
			CustomDomains: customDomains,
		}
		if app.Autoscaling != nil {
			mi.Autoscaling = &manifests.AutoscalingConfig{
				MinReplicas:  app.Autoscaling.MinReplicas,
				MaxReplicas:  app.Autoscaling.MaxReplicas,
				TargetCPU:    app.Autoscaling.TargetCPU,
				TargetMemory: app.Autoscaling.TargetMemory,
			}
		}
		result = append(result, mi)
	}

	return result, nil
}

// BuildAppRelease constructs an AppRelease for the build callback.
// Used only by BuildReconcileLoop (not by DomainProvisioner).
func BuildAppRelease(registryURL, tenantID, projectID string, projectRef naming.ProjectRef, appName, commitSHA, buildID, environment, baseDomain, appType, rendering string) AppRelease {
	imageRef := naming.ImageTag(registryURL, tenantID, projectRef, appName, naming.BuildImageTag(commitSHA, buildID))
	url := ""
	if appType == "server" {
		url = naming.AppURL(tenantID, projectID, appName, environment, baseDomain)
	}
	return AppRelease{
		Name:        appName,
		ImageDigest: imageRef,
		URL:         url,
		Type:        appType,
		Rendering:   rendering,
	}
}
