// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package renderschemagensql

import (
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// A committed schema.gen.sql that differs from the dump of the migrated
// database fails, and the failure says how to regenerate it.
func TestCompareSchemaRefusesAStaleFileAndNamesTheFix(t *testing.T) {
	dumped := "CREATE TABLE public.a (\n    id text\n);\n\nCREATE TABLE public.b (\n    id text\n);"
	committed := "CREATE TABLE public.a (\n    id text\n);"

	err := compareSchema(committed, dumped)

	if !errors.Is(err, ErrSchemaStale) {
		t.Fatalf("compareSchema(stale) = %v; want ErrSchemaStale", err)
	}
	for _, want := range []string{"task db:render-schema", "CREATE TABLE public.b"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure does not mention %q:\n%v", want, err)
		}
	}
}

func TestCompareSchemaAcceptsTheFileTheRenderWrites(t *testing.T) {
	dumped := "CREATE TABLE public.a (\n    id text\n);"
	if err := compareSchema(dumped, dumped); err != nil {
		t.Errorf("compareSchema(identical) = %v; want nil", err)
	}
}

func TestVerifyOutcomeFailsOnlyWhenStale(t *testing.T) {
	if got := (VerifyOutcome{Stale: true}).Verdict(); got != verdict.Fail {
		t.Errorf("stale verdict = %v; want Fail", got)
	}
	if got := (VerifyOutcome{}).Verdict(); got != verdict.Pass {
		t.Errorf("current verdict = %v; want Pass", got)
	}
}
