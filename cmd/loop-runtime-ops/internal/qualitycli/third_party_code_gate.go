// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/thirdpartycode"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "third-party-code",
		Summary: "Code copied from other projects sits in a third-party root with its license, METADATA and SPDX lines, and THIRD_PARTY_NOTICES names it.",
		Setup:   setupThirdPartyCode,
	})
}

func setupThirdPartyCode(_ *flag.FlagSet) Check {
	return func(inv Invocation) (verdict.Result, error) {
		o := thirdpartycode.Check(thirdpartycode.Config{Root: inv.Root})
		if o.Verdict() == verdict.Fail {
			inv.Stderr.Printf("FAIL: %d problem(s) with code copied from other projects:\n", len(o.Violations))
			for _, v := range o.Violations {
				inv.Stderr.Printf("  %s\n", v)
			}
			inv.Stderr.Println("Copied code goes in <module>/third_party/<project>/ with the project's LICENSE and a")
			inv.Stderr.Println("METADATA file, or in a directory with both; THIRD_PARTY_NOTICES names it.")
			return o, nil
		}
		inv.Stdout.Printf("PASS: %d third-party root(s), each with its license and notice.\n", len(o.Roots))
		return o, nil
	}
}
