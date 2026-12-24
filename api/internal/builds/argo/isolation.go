// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	forge "github.com/getloopscale/argo-workflows-go"
	"github.com/getloopscale/argo-workflows-go/model"

	"github.com/getloopscale/loop-runtime/pkg/buildisolation"
)

// Isolation of the build (#1376).
//
// A tenant's code runs in the language steps (its lockfile, its install and build scripts) and in
// the image step (its Dockerfile's RUN lines). Those steps, and every step that shares their
// workspace volume, run on the build pool: nodes labelled BuildPoolLabelKey=BuildPoolUntrusted and
// tainted BuildPoolTaintKey=BuildPoolUntrusted:NoSchedule, a taint nothing of the platform
// tolerates. The steps that hold the signing key or identity run away from that pool and never
// mount the workspace.
//
// The steps that run tenant code also:
//   - run as untrustedServiceAccountName, which has no IAM role and no RBAC, in a workflow whose
//     automountServiceAccountToken is false, so their main container holds no Kubernetes token
//     and no IRSA token (the Argo executor reports results as a ServiceAccount of its own, set by
//     the controller's workflowDefaults in infra/helm/argo-workflows/values.yaml);
//   - carry BuildTrustLabelKey=BuildTrustUntrusted, which selects their egress NetworkPolicy
//     (charts/loop-runtime-build-cwts/templates/network-policy.yaml);
//   - run under RuntimeDefault seccomp, with no capability and no privilege escalation, except
//     the image step, which runs rootless BuildKit under BuildKitSeccompProfile, written on the
//     pool's nodes by charts/loop-runtime-build-node-profiles.
//
// The names live in pkg/buildisolation, which the chart tests read too.
const (
	BuildPoolLabelKey           = buildisolation.PoolLabelKey
	BuildPoolTaintKey           = buildisolation.PoolTaintKey
	BuildPoolUntrusted          = buildisolation.PoolUntrusted
	BuildTrustLabelKey          = buildisolation.TrustLabelKey
	BuildTrustUntrusted         = buildisolation.TrustUntrusted
	BuildKitSeccompProfile      = buildisolation.BuildKitSeccompProfile
	untrustedServiceAccountName = buildisolation.UntrustedServiceAccount
)

// buildPoolTolerations lets a step onto the build pool.
func buildPoolTolerations() []model.Toleration {
	return []model.Toleration{{Key: BuildPoolTaintKey, Operator: "Equal", Value: BuildPoolUntrusted, Effect: "NoSchedule"}}
}

// buildPoolNodeSelector keeps a step on the build pool.
func buildPoolNodeSelector() map[string]string {
	return map[string]string{BuildPoolLabelKey: BuildPoolUntrusted}
}

// offBuildPoolAffinity keeps a step off the build pool. It replaces the workflow's affinity for
// that step, so the step is not co-located with the workspace either.
func offBuildPoolAffinity() *model.Affinity {
	return &model.Affinity{NodeAffinity: &model.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &model.NodeSelector{
			NodeSelectorTerms: []model.NodeSelectorTerm{{
				MatchExpressions: []model.NodeSelectorRequirement{{Key: BuildPoolLabelKey, Operator: "DoesNotExist"}},
			}},
		},
	}}
}

// onBuildPool schedules a platform step that shares the workspace volume on the build pool.
func onBuildPool(c *forge.Container) *forge.Container {
	c.Tolerations = buildPoolTolerations()
	c.NodeSelector = buildPoolNodeSelector()
	return c
}

// runsTenantCode applies the rules of a step that runs tenant code. The image step keeps its own
// seccomp profile and capabilities: rootlesskit needs the user namespace and newuidmap's setuid.
func runsTenantCode(c *forge.Container) *forge.Container {
	onBuildPool(c)
	c.ServiceAccountName = untrustedServiceAccountName
	if c.Labels == nil {
		c.Labels = map[string]string{}
	}
	c.Labels[BuildTrustLabelKey] = BuildTrustUntrusted
	if c.SecurityContext == nil {
		c.SecurityContext = &model.SecurityContext{}
	}
	if c.SecurityContext.SeccompProfile == nil {
		c.SecurityContext.SeccompProfile = &model.SeccompProfile{Type: "RuntimeDefault"}
		c.SecurityContext.AllowPrivilegeEscalation = forge.Ptr(false)
		c.SecurityContext.Capabilities = &model.Capabilities{Drop: []string{"ALL"}}
	}
	return c
}
