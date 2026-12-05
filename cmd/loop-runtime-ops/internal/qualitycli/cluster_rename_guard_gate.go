// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/clusterrenameguard"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "cluster-rename-guard",
		Summary: "Proves the cluster rename (B-001: mgmt->core, vault->secrets) touched only cluster identifiers. Asserts every line a pre-rename baseline classified GENERIC still exists byte-for-byte — `vault` carries 74 such lines naming OpenBao, `mgmt` carries zero. Refuses to run when the baseline cannot be proven an ancestor of HEAD, because a baseline captured after the first edit compares the new state with itself and passes forever. T0.1 of plans/cluster-rename-core-secrets-plan.md.",
		Setup:   setupClusterRenameGuard,
	})
}

// setupClusterRenameGuard proves that the cluster rename (B-001: mgmt → core,
// vault → secrets) touched only cluster identifiers, never a line where the
// same word meant something else.
//
// Task T0.1 of the cluster-rename plan (B-001). At
// 1.388 changed occurrences a human reviewing the diff catches errors of form,
// not of classification — so this gate is the real reviewer.
func setupClusterRenameGuard(fs *flag.FlagSet) Check {
	// Versioned, so it reaches whoever clones. It lived under `.claude/` until
	// 2026-09-16 — gitignored, and deleted with 1,380 other files by `3d4075ca3` — which
	// made this gate fail on a missing file rather than report anything about the rename.
	baseline := fs.String("baseline",
		"infra/quality/snapshots/cluster-topology-naming-generic-baseline.json",
		"baseline of GENERIC occurrences captured before the rename")
	skipAncestry := fs.Bool("skip-ancestry-check", false,
		"skip the guard that refuses a baseline captured after the rename began (EC-1)")
	return func(inv Invocation) (verdict.Result, error) {
		outcome, err := clusterrenameguard.Check(clusterrenameguard.Config{
			RepoRoot:          inv.Root,
			BaselinePath:      *baseline,
			SkipAncestryCheck: *skipAncestry,
		})
		if err != nil {
			return nil, err
		}
		if outcome.Verdict() == verdict.Fail {
			inv.Stderr.Println("cluster-rename-guard: FAIL — generic occurrences were modified")
			for _, f := range outcome.Failures {
				inv.Stderr.Printf("  %s\n", f)
			}
			return outcome, nil
		}
		inv.Stdout.Printf("cluster-rename-guard: PASS — %d generic occurrence(s) survived the rename unchanged\n", outcome.Checked)
		return outcome, nil
	}
}
