// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"path/filepath"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/billinglayers"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "billing-layers",
		Summary: "Billing layers must be enumerable and owned; closed debt without coverage fails.",
		Setup:   setupBillingLayers,
	})
}

// setupBillingLayers checks that the billing CHAIN stays enumerable and owned.
// Its sibling billing-secrets covers ONE layer; this covers the list of all of
// them, which is what B-038 measured: "the fifth layer was born without the
// check the other four had".
func setupBillingLayers(fs *flag.FlagSet) Check {
	sibling := fs.String("sibling-root", "", "root of ../loop-console (default: the sibling of --root)")
	return func(inv Invocation) (verdict.Result, error) {
		if *sibling == "" {
			*sibling = filepath.Join(inv.Root, "..", "loop-console")
		}

		out, err := billinglayers.Check(billinglayers.Config{RepoRoot: inv.Root, SiblingRoot: *sibling})
		if err != nil {
			return nil, err
		}
		if out.Verdict() == verdict.Fail {
			// No branch returns 0 without a verdict: a guard that does not resolve,
			// closed debt without coverage, or an undeclared new layer all fail here.
			inv.Stderr.Printf("billing-layers: FAIL — %v\n", out.Violation)
			return out, nil
		}
		inv.Stdout.Printf("billing-layers: PASS — %s\n", out.Reason)
		return out, nil
	}
}
