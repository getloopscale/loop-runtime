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

	"gopkg.in/yaml.v3"
)

// The cell identity journey checks the cells staging gives a delivery identity, under the
// trust domain it gives them: the validation names what the environment provisions (#1094).
func TestStagingValidatesTheCellsItGivesADeliveryIdentity(t *testing.T) {
	var environment struct {
		CellIdentity struct {
			Enabled     bool     `yaml:"enabled"`
			TrustDomain string   `yaml:"trustDomain"`
			Cells       []string `yaml:"cells"`
		} `yaml:"cellIdentity"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")), &environment); err != nil {
		t.Fatal(err)
	}
	if !environment.CellIdentity.Enabled || len(environment.CellIdentity.Cells) == 0 {
		t.Fatal("staging gives no cell a delivery identity: this test checks nothing")
	}
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for name, want := range map[string]string{
		"LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS":        strings.Join(environment.CellIdentity.Cells, " "),
		"LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_TRUST_DOMAIN": environment.CellIdentity.TrustDomain,
	} {
		if !regexp.MustCompile(`(?m)^` + name + `=` + regexp.QuoteMeta(want) + `$`).MatchString(run.env) {
			t.Errorf("the suite runs without %s=%s:\n%s", name, want, run.env)
		}
	}
	if !slices.Contains(run.journeys(), "cell-identity") {
		t.Errorf("staging does not run cell-identity: %v", run.journeys())
	}
}

// A cell whose identity is broken fails the run: the spec is a live journey with the label its
// group selects, and it never calls Skip.
func TestTheCellIdentityJourneyFailsInsteadOfSkipping(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_cell_identity_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_cell_identity_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"cell-identity"`).Match(spec) {
		t.Error("journey_cell_identity_live_test.go carries no cell-identity label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the cell identity journey calls Skip: a broken identity must fail, not pass as skipped")
	}
}

// The cells that deliver by operator serve the write barrier, and the validation checks it
// there with the cell identity journey, in the same group (#1296, #1538).
func TestStagingValidatesTheBarrierOnTheCellsThatDeliverByOperator(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if !slices.Contains(run.journeys(), "cell-barrier") {
		t.Errorf("staging does not run cell-barrier: %v", run.journeys())
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_cell_barrier_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_cell_barrier_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"cell-barrier"`).Match(spec) {
		t.Error("journey_cell_barrier_live_test.go carries no cell-barrier label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the cell barrier journey calls Skip: a barrier that is down must fail, not pass as skipped")
	}
}

// The first deploy through the cell operator is validated on staging, in a group of its own,
// as a live journey that fails instead of skipping (#1062, slice 0).
func TestStagingValidatesTheFirstDeployThroughTheCellOperator(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if !slices.Contains(run.journeys(), "cell-operator-deploy") {
		t.Errorf("staging does not run cell-operator-deploy: %v", run.journeys())
	}
	if !slices.Contains(strings.Split(strings.TrimSpace(run.groups), "\n"), "cells: cell-operator-deploy") {
		t.Errorf("cell-operator-deploy has no group of its own:\n%s", run.groups)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_cell_operator_deploy_live_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), "//go:build live") {
		t.Error("journey_cell_operator_deploy_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"cell-operator-deploy"`).Match(spec) {
		t.Error("journey_cell_operator_deploy_live_test.go carries no cell-operator-deploy label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the cell operator deploy journey calls Skip: a deploy that does not arrive must fail, not pass as skipped")
	}
}
