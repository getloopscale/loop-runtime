// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// formal/delivery/check.sh splits its quick profile into groups, and formal.yml runs each
// group as a job of its own. Every check must land in exactly one group the matrix runs, the
// matrix must run every group the script lists and no group twice, and the job "TLC (quick)"
// must refuse a run that misses the proof of any one of those groups. The checks that take
// most of the time sit in different groups, so no single job carries them together.

const deliveryScript = "formal/delivery/check.sh"

// deliveryChecks lists every check of the quick profile with its group, as check.sh prints
// them with FORMAL_LIST_CHECKS=true: one "<group> <config> <module>" line per check.
func deliveryChecks(t *testing.T) map[string]string {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "formal", "delivery", "check.sh"), "quick")
	// FORMAL_LIST_GROUPS keeps a script that does not know FORMAL_LIST_CHECKS from starting TLC.
	cmd.Env = append(os.Environ(), "FORMAL_LIST_GROUPS=true", "FORMAL_LIST_CHECKS=true")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check.sh quick with FORMAL_LIST_CHECKS=true: %v (a check without a group fails the listing):\n%s", err, out)
	}
	groupOf := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("listing line %q is not \"<group> <config> <module>\"", line)
		}
		group, config := fields[0], fields[1]
		if earlier, ok := groupOf[config]; ok {
			t.Errorf("check %s is listed twice, in groups %s and %s, so CI checks it twice", config, earlier, group)
		}
		groupOf[config] = group
	}
	if len(groupOf) == 0 {
		t.Fatal("check.sh quick lists no check")
	}
	return groupOf
}

// deliveryMatrixGroups returns the groups formal.yml runs with check.sh, failing on a group
// the matrix runs twice.
func deliveryMatrixGroups(t *testing.T) map[string]bool {
	t.Helper()
	groups := map[string]bool{}
	seen := map[string]bool{}
	for _, g := range formalMatrix(t) {
		if seen[g.Group] {
			t.Errorf("formal.yml runs group %s twice", g.Group)
		}
		seen[g.Group] = true
		if g.Script == deliveryScript {
			groups[g.Group] = true
		}
	}
	return groups
}

func TestEveryDeliveryCheckRunsInExactlyOneGroupOfTheMatrix(t *testing.T) {
	groupOf := deliveryChecks(t)
	matrix := deliveryMatrixGroups(t)
	listed := map[string]bool{}
	for config, group := range groupOf {
		listed[group] = true
		if !matrix[group] {
			t.Errorf("check %s is in group %s, which formal.yml does not run with %s", config, group, deliveryScript)
		}
	}
	for group := range matrix {
		if !listed[group] {
			t.Errorf("formal.yml runs group %s with %s, which selects no check of the quick profile", group, deliveryScript)
		}
	}
}

// The three slowest checks of the quick profile on ubuntu-latest (4 processors), measured on
// merge group run 52104902516, where the single delivery group reached its 10 minute limit:
// absence-recreate-open-record 104s, safety-cell-lost 116s and progress 99s (120s on run
// 52023916812). Two of them in one group would take most of a 5 minute step on a slow runner.
func TestTheSlowestDeliveryChecksRunInDifferentGroups(t *testing.T) {
	groupOf := deliveryChecks(t)
	byGroup := map[string][]string{}
	for _, config := range []string{"absence-recreate-open-record", "safety-cell-lost", "progress"} {
		group, ok := groupOf[config]
		if !ok {
			t.Fatalf("check %s is not in the quick profile", config)
		}
		byGroup[group] = append(byGroup[group], config)
	}
	for group, configs := range byGroup {
		if len(configs) > 1 {
			sort.Strings(configs)
			t.Errorf("group %s holds %s", group, strings.Join(configs, " and "))
		}
	}
}

// The slowest checks of ApplyDesign, measured on pull request run 52427859257 (ubuntu-latest):
// handoff-safety 200s, scale-alternate-safety 114s and recovery-safety 59s, of 1009s for the
// whole of the one apply-design group. The merge group runs slower (325s, 189s and 95s), and
// on run 52432889340 that group ran past its 22 minute step (#1246): each of the three leads a
// group of its own. The checks of the objects a candidate defers while an owner holds them
// (#1739) took 183s (held-deadline) and 141s (held-converge) on pull request run 52753490577,
// where with the other progress checks and the mutants they ran that group past its 12 minute
// step. Each leads a group of its own, and so do the slowest of the other progress checks
// (converge-without-content-protection, 130s on 2 CPUs of the test runner host) and a mutant.
// On pull request run 52764444163 apply-design took 584s of its 588s budget, 396s of them
// recovery-safety, and apply-design-handoff 545s of 546s: recovery-safety, the next slowest of
// apply-design (issuance-deletion-safety, 33s) and each check of the handoff run apart.
func TestTheSlowestApplyDesignChecksRunInDifferentGroups(t *testing.T) {
	groupOf := deliveryChecks(t)
	byGroup := map[string][]string{}
	for _, config := range []string{"apply-design-handoff-safety", "apply-design-scale-alternate-safety", "apply-design-recovery-safety",
		"apply-design-progress-handoff", "apply-design-progress-handoff-without-recovery", "apply-design-issuance-deletion-safety",
		"apply-design-barrier-safety", "apply-design-scale-alternate-traffic-safety", "apply-design-scale-objects-safety",
		"apply-design-progress-held-deadline", "apply-design-progress-held-converge",
		"apply-design-progress-converge-without-content-protection", "apply-design-mutant-certifydeferred"} {
		group, ok := groupOf[config]
		if !ok {
			t.Fatalf("check %s is not in the quick profile", config)
		}
		byGroup[group] = append(byGroup[group], config)
	}
	for group, configs := range byGroup {
		if len(configs) > 1 {
			sort.Strings(configs)
			t.Errorf("group %s holds %s", group, strings.Join(configs, " and "))
		}
	}
}

func TestTheGateRefusesARunWithoutTheProofOfAnyDeliveryGroup(t *testing.T) {
	matrix := deliveryMatrixGroups(t)
	if len(matrix) < 2 {
		t.Fatalf("formal.yml runs %d groups with %s, want the quick profile split into several", len(matrix), deliveryScript)
	}
	for group := range matrix {
		t.Run(group, func(t *testing.T) {
			dir := writeProofs(t, func(script string) string { return script + " quick " + proofCommit })
			if err := os.Remove(filepath.Join(dir, group)); err != nil {
				t.Fatal(err)
			}
			out, code := runPassedGroups(t, dir, proofCommit)
			if code != 1 || !strings.Contains(out, "  "+group+" "+deliveryScript) {
				t.Fatalf("exit %d, want 1 with group %s expected:\n%s", code, group, out)
			}
		})
	}
}
