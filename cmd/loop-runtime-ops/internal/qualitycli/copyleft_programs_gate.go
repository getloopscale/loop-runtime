// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/copyleftprograms"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "copyleft-programs",
		Summary: "No known GPL, LGPL, AGPL or BSL program (MinIO, mc) in a Dockerfile, a published image, an environment pin or a helmfile chart.",
		Setup:   setupCopyleftPrograms,
	})
}

func setupCopyleftPrograms(_ *flag.FlagSet) Check {
	return func(inv Invocation) (verdict.Result, error) {
		o, err := copyleftprograms.Check(copyleftprograms.Config{Root: inv.Root})
		if err != nil {
			return nil, err
		}
		if o.Verdict() == verdict.Fail {
			for _, v := range o.Violations {
				inv.Stdout.Printf("COPYLEFT-PROGRAM VIOLATION: %s\n", v)
			}
			inv.Stderr.Printf("\nFAIL: %d place(s) carry a copyleft program.\n", len(o.Violations))
			inv.Stderr.Println("Fix: replace the program with one under a permissive license. There is no allowlist.")
			return o, nil
		}
		inv.Stdout.Printf("PASS: %d Dockerfile(s) and %d published image(s) carry no known copyleft program.\n", o.Dockerfiles, o.Images)
		return o, nil
	}
}
