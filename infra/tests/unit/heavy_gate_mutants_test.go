// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gateMutantsTree is a gate tree with an operators module whose package guard has mutants: they
// edit guard.go and a chart template, which the package's tests name by a relative path.
func gateMutantsTree(t *testing.T, changed ...string) *gateTree {
	t.Helper()
	g := newGateTree(t, gateUnitPasses)
	g.write("operators/go.mod", "module github.com/getloopscale/loop-runtime/operators\n\ngo 1.26\n")
	g.write("operators/internal/guard/guard.go", "package guard\n\nfunc Allowed() bool { return false }\n")
	g.write("operators/internal/guard/mutation_test.go", "package guard\n\nimport \"testing\"\n\nconst policy = \"../../../charts/policies/templates/guard.yaml\"\n\nfunc TestMutationsAreCaught(t *testing.T) { _ = policy }\n")
	g.write("operators/internal/other/other.go", "package other\n")
	// A package whose mutants edit Go source alone: its tests name no other file.
	g.write("operators/internal/plain/plain.go", "package plain\n")
	g.write("operators/internal/plain/mutation_test.go", "package plain\n\nimport \"testing\"\n\nfunc TestMutationsAreCaught(t *testing.T) {}\n")
	// A package whose mutants run on a kind cluster, in operator-apply-kind, which the gate does
	// not run and does not stand for.
	g.write("operators/internal/kindcell/kindcell.go", "package kindcell\n")
	g.write("operators/internal/kindcell/mutation_test.go", "//go:build kind\n\npackage kindcell\n\nimport \"testing\"\n\nfunc TestMutationsAreCaught(t *testing.T) {}\n")
	g.write("charts/policies/templates/guard.yaml", "rule: deny\n")
	g.write("charts/policies/templates/unread.yaml", "rule: none\n")
	g.write("node_modules/.gate-changed-files", strings.Join(changed, "\n")+"\n")
	return g.commit()
}

// A head that changes what a package's mutants read, its own Go source or a file a mutant edits,
// is GATE-BLIND until the gate runs those mutants (#1976): the gate never says GREEN over a
// check it did not make. A change the mutants do not read, and the base, which changes
// nothing, are not.
func TestTheGateIsBlindOnTheMutantsOfAChangedPackage(t *testing.T) {
	for name, tc := range map[string]struct {
		changed []string
		blind   string // the package the run is blind on, "" for none
	}{
		"the package's source":                                   {[]string{"operators/internal/guard/guard.go"}, "operators/internal/guard"},
		"a template a mutant edits":                              {[]string{"charts/policies/templates/guard.yaml"}, "operators/internal/guard"},
		"the source of a package whose tests name no other file": {[]string{"operators/internal/plain/plain.go"}, "operators/internal/plain"},
		"another package":                                        {[]string{"operators/internal/other/other.go"}, ""},
		"a package whose mutants run on kind":                    {[]string{"operators/internal/kindcell/kindcell.go"}, ""},
		"a template no mutant reads":                             {[]string{"charts/policies/templates/unread.yaml"}, ""},
		"nothing, as on the base":                                {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := gateMutantsTree(t, tc.changed...)
			out, code := g.job("mutants")
			blind, err := os.ReadFile(filepath.Join(g.dir, "mutants.blind"))
			if err != nil {
				t.Fatalf("gate-job.sh mutants wrote no mutants.blind (exit %d):\n%s", code, out)
			}
			var on []string
			for _, pkg := range []string{"operators/internal/guard", "operators/internal/plain", "operators/internal/kindcell"} {
				if strings.Contains(string(blind), "mutants of "+pkg+" read") {
					on = append(on, pkg)
				}
			}
			want := []string{}
			if tc.blind != "" {
				want = []string{tc.blind}
			}
			if strings.Join(on, " ") != strings.Join(want, " ") || (code == 4) != (tc.blind != "") || strings.Count(string(blind), "\n") != len(want) {
				t.Errorf("gate-job.sh mutants exited %d, blind on %v, want %v:\n%s\n%s", code, on, want, blind, out)
			}
		})
	}
}

// A job without the list of the files the head changes cannot tell which mutants to run.
func TestTheGateIsBlindWithoutTheFilesTheHeadChanges(t *testing.T) {
	g := gateMutantsTree(t)
	if err := os.Remove(filepath.Join(g.dir, "node_modules", ".gate-changed-files")); err != nil {
		t.Fatal(err)
	}
	out, code := g.job("mutants")
	assertBlind(t, out, code, "the job has no list of the files the head changes")
}

// heavy-gate.sh gives the head's job the files it changes against the base, and the base's job
// none.
func TestTheGateListsTheFilesTheHeadChanges(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	base, err := exec.Command("git", "-C", g.dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	g.write("operators/internal/guard/guard.go", "package guard\n")
	g.commit2(t)
	script := filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh")
	for _, tc := range []struct{ base, sha, want string }{
		{strings.TrimSpace(string(base)), "HEAD", "operators/internal/guard/guard.go\n"},
		{strings.TrimSpace(string(base)), strings.TrimSpace(string(base)), ""},
	} {
		out, err := exec.Command("bash", script, "changed", "x", g.dir, tc.base, tc.sha).CombinedOutput()
		if err != nil || string(out) != tc.want {
			t.Errorf("heavy-gate.sh changed %s..%s = %q (%v), want %q", tc.base, tc.sha, out, err, tc.want)
		}
	}
}

func (g *gateTree) commit2(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "head"}} {
		if out, err := exec.Command("git", append([]string{"-C", g.dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// The gate does not run the mutants behind the kind build tag, operator-apply-kind does: the
// mutants suite names each such package it leaves to that workflow, and the verdict lists them,
// so a GREEN says which proof still comes from CI.
func TestTheGateDefersTheKindMutantsToCIAndSaysSo(t *testing.T) {
	g := gateMutantsTree(t, "operators/internal/kindcell/kindcell.go")
	out, code := g.job("mutants")
	deferred, err := os.ReadFile(filepath.Join(g.dir, "mutants.deferred"))
	want := "DEFERRED-TO-CI operator-apply-kind operators/internal/kindcell\n"
	if err != nil || string(deferred) != want || code != 0 {
		t.Fatalf("gate-job.sh mutants exited %d and deferred %q (%v), want 0 and %q:\n%s", code, deferred, err, want, out)
	}
	base := t.TempDir()
	for _, f := range []string{"gate.done", "mutants.fails", "mutants.blind"} {
		if err := os.WriteFile(filepath.Join(base, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vout, vcode := verdict(t, g.dir, base)
	if vcode != 0 || !strings.Contains(vout, "deferred to CI:\n"+want) || !strings.Contains(vout, "VERDICT GREEN") {
		t.Errorf("gate-verdict.sh exited %d, want 0 with VERDICT GREEN listing %q:\n%s", vcode, want, vout)
	}
}
