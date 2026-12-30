// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A witness of ApplyDesign searches only the behaviors that keep the order of its
// interleaving (WitnessGuide). Without the guide, witness 10 took 2,420,568 distinct states
// and 337 s on a GitHub runner at 600e15aa8, past the 7 minute step of its group; with it,
// 294,949. The guide is sound only where TLC looks for one behavior that exists: in a safety,
// mutant or progress configuration a constraint would remove the states where a violation
// lives. So every quick witness uses it, nothing else does, and each witness has an unguided
// twin in the deep profile.
func TestOnlyTheQuickWitnessesOfApplyDesignSearchUnderTheGuide(t *testing.T) {
	dir := filepath.Join(repoRoot(), "formal", "delivery")
	configs, err := filepath.Glob(filepath.Join(dir, "apply-design-*.cfg"))
	if err != nil || len(configs) == 0 {
		t.Fatalf("no ApplyDesign configuration in %s (%v): this test checks nothing", dir, err)
	}
	quickWitness := regexp.MustCompile(`^apply-design-witness-[0-9]+\.cfg$`)
	unguidedWitness := regexp.MustCompile(`^apply-design-witness-([0-9]+)-unguided-deep\.cfg$`)
	witnesses, unguided := map[string]bool{}, map[string]bool{}
	for _, path := range configs {
		body, err := os.ReadFile(path) //nolint:gosec // G304: a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		guided := strings.Contains("\n"+string(body), "\nACTION_CONSTRAINT WitnessGuide\n")
		constrained := strings.Contains("\n"+string(body), "\nACTION_CONSTRAINT")
		switch {
		case quickWitness.MatchString(name):
			witnesses[strings.TrimSuffix(strings.TrimPrefix(name, "apply-design-witness-"), ".cfg")] = true
			if !guided {
				t.Errorf("%s searches without ACTION_CONSTRAINT WitnessGuide", name)
			}
		case unguidedWitness.MatchString(name):
			unguided[unguidedWitness.FindStringSubmatch(name)[1]] = true
			if constrained {
				t.Errorf("%s is the unguided twin of a witness but has an ACTION_CONSTRAINT", name)
			}
		case constrained:
			t.Errorf("%s is no witness but has an ACTION_CONSTRAINT, which could hide a violation", name)
		}
	}
	if len(witnesses) == 0 {
		t.Fatal("no witness configuration of ApplyDesign: this test checks nothing")
	}
	for w := range witnesses {
		if !unguided[w] {
			t.Errorf("witness %s has no apply-design-witness-%s-unguided-deep.cfg for the deep profile", w, w)
		}
	}
	checks, err := os.ReadFile(filepath.Join(dir, "apply-design-checks.txt")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	for w := range unguided {
		line := "deep apply-design-witness-" + w + "-unguided-deep invariant:WitnessUnreached"
		if !strings.Contains("\n"+string(checks), "\n"+line+"\n") {
			t.Errorf("apply-design-checks.txt lacks %q", line)
		}
	}
}
