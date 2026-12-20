// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every validation deploys an app on a tenant pinned to each cell (#1002): with every
// validation tenant on cell-0, a cell Argo CD no longer reconciled went unseen for hours.
// The journey has a group of its own, so its first deploys get the group's whole time.
func TestValidateDeploysOnEveryCellInAGroupOfItsOwn(t *testing.T) {
	groups, journeys := journeyGroupFilters(t)
	if !slices.Contains(journeys, "every-cell") {
		t.Fatalf("JOURNEYS does not select every-cell: %v", journeys)
	}
	for _, g := range groups {
		if slices.Contains(g.labels, "every-cell") && len(g.labels) != 1 {
			t.Errorf("every-cell shares its group with %v", g.labels)
		}
	}
}

// The journey reads the cells, the admin secret and the tenants on core, and pins through
// the API's service: run_suite gives the suite both.
func TestValidateGivesTheSuiteCoreAndTheAPIService(t *testing.T) {
	_, body := validateScript(t)
	for _, want := range []string{"LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT=", "LOOP_RUNTIME_DOGFOOD_API_INTERNAL_URL=", "LOOP_RUNTIME_DOGFOOD_CELL_CONTEXTS="} {
		if !strings.Contains(body, want) {
			t.Errorf("run_suite does not export %s", strings.TrimSuffix(want, "="))
		}
	}
}

// A cell that cannot deploy fails the run: the spec is a live journey with the label the
// group selects, and it never calls Skip.
func TestTheEveryCellJourneyFailsInsteadOfSkipping(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_every_cell_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_every_cell_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"every-cell"`).Match(spec) {
		t.Error("journey_every_cell_live_test.go carries no every-cell label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the every-cell journey calls Skip: a cell that cannot deploy must fail, not pass as skipped")
	}
}
