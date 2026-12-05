// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/correlationheader"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func init() {
	register(Gate{
		Name:    "correlation-header",
		Summary: "Correlation-ID header is forwarded across the request path.",
		Setup:   setupCorrelationHeader,
	})
}

// setupCorrelationHeader scans every HTTP package of api/internal for direct
// r.Header.Get("(X-)?Correlation-ID") literals. Handlers MUST go through
// api/internal/correlation.Read(r) instead (T6.1 of plan
// 2026-06-01-p3-infra-observability-test-debt, ADR D5 — closes val-002).
func setupCorrelationHeader(_ *flag.FlagSet) Check {
	return func(inv Invocation) (verdict.Result, error) {
		outcome, err := correlationheader.Check(correlationheader.Config{RepoRoot: inv.Root})
		if err != nil {
			return nil, err
		}
		if outcome.Verdict() == verdict.Fail {
			inv.Stderr.Printf("correlation-header: FAIL — %d direct r.Header.Get(\"(X-)?Correlation-ID\") call(s) in the HTTP packages:\n", len(outcome.Findings))
			for _, v := range outcome.Findings {
				inv.Stderr.Printf("  %s\n", v)
			}
			inv.Stderr.Println("")
			inv.Stderr.Println("Fix: replace with `id := correlation.Read(r)` (api/internal/correlation).")
			inv.Stderr.Println("The helper handles backward-compat (X-Correlation-ID fallback) + deprecation WARN.")
			return outcome, nil
		}
		inv.Stdout.Printf("correlation-header: PASS — no direct r.Header.Get((X-)?Correlation-ID) in the HTTP packages of api/internal (%s)\n", outcome.Summary())
		return outcome, nil
	}
}
