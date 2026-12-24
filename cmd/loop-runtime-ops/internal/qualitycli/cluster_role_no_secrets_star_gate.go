// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/clusterrolenosecretsstar"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "cluster-role-no-secrets-star",
		Summary: "Forbids cluster-wide secrets/configmaps RBAC grants.",
		Setup:   setupClusterRoleNoSecretsStar,
	})
}

// setupClusterRoleNoSecretsStar is the Go home for the
// cluster-role-no-secrets-star gate (T5.15 of plan 2026-06-02-openbao-adoption
// v1.3). Walks templates/clusterrole.yaml in charts/ + infra/helm/ and FAILs
// on any cluster-wide secrets/configmaps grant, whatever block encloses it. It
// registers no flags: a list of exempted charts would let one flag turn the
// gate off (#1374).
func setupClusterRoleNoSecretsStar(*flag.FlagSet) Check {
	return func(inv Invocation) (verdict.Result, error) {
		outcome, err := clusterrolenosecretsstar.Check(clusterrolenosecretsstar.Config{RepoRoot: inv.Root})
		if err != nil {
			return nil, err
		}
		inv.Stderr.Print(clusterrolenosecretsstar.FormatOutcome(outcome))
		return outcome, nil
	}
}
