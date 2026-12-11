// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/pulumirequiredsecrets"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "pulumi-required-secrets",
		Summary: "T1.5 — the prod and drill Pulumi stacks carry the required secret keys as config entries (a comment does not count). Prod=4 keys, drill=3 (DO token via env var per D7' sponsor override). M-Migrate2 2026-07-07 replaces infra/tests/docs/pulumi-required-secrets_test.sh.",
		Setup:   setupPulumiRequiredSecrets,
	})
}

// setupPulumiRequiredSecrets enforces T1.5: the prod and drill stacks carry
// the required secret keys as config entries.
// Migrated from infra/tests/docs/pulumi-required-secrets_test.sh
// (M-Migrate2 continuation 2026-07-07 — final KEEP-CI-WIRED wave).
func setupPulumiRequiredSecrets(_ *flag.FlagSet) Check {
	return func(inv Invocation) (verdict.Result, error) {
		outcome, err := pulumirequiredsecrets.Check(pulumirequiredsecrets.Config{RepoRoot: inv.Root})
		if err != nil {
			return nil, err
		}
		if outcome.Verdict() == verdict.Fail {
			inv.Stderr.Printf("pulumi-required-secrets: FAIL — %d issue(s):\n", len(outcome.Failures))
			for _, f := range outcome.Failures {
				inv.Stderr.Printf("  %s\n", f)
			}
			return outcome, nil
		}
		inv.Stdout.Println("pulumi-required-secrets: PASS — prod(4) + drill(3) secrets are config entries in Pulumi.<env>.yaml")
		return outcome, nil
	}
}
