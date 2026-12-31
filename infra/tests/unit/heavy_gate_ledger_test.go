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

// Nothing kept which heavy-gate rounds went green and how long they took: the table of the
// cycle's six stages (2026-12-31) had no p50 for development. `heavy-gate.sh result` appends each
// round that reached a verdict to <root>/gate-ledger.tsv on the host, once, through gate-record.sh.

const (
	ledgerHead = "1111111111111111111111111111111111111111"
	ledgerBase = "2222222222222222222222222222222222222222"
)

// ledgerHost is a host directory with one finished round, g, of the pkg suite on both sides, and
// a fake ssh that runs the remote command here.
type ledgerHost struct {
	t    *testing.T
	root string
	bin  string
}

func newLedgerHost(t *testing.T, headFails, baseCI string) *ledgerHost {
	t.Helper()
	h := &ledgerHost{t: t, root: t.TempDir(), bin: t.TempDir()}
	for side, fails := range map[string]string{"head": headFails, "base": ""} {
		dir := filepath.Join(h.root, "g-"+side+"-pkg")
		h.write(filepath.Join(dir, "gate.done"), "rc=0\n")
		h.write(filepath.Join(dir, "pkg.fails"), fails)
		h.write(filepath.Join(dir, "pkg.blind"), "")
		h.write(filepath.Join(h.root, "g-"+side+".gate"), "pkg "+dir+" - -\n")
	}
	h.write(filepath.Join(h.root, "g.changelog"), "rc=0\n")
	h.write(filepath.Join(h.root, "g.base-ci"), baseCI+"\n")
	h.write(filepath.Join(h.root, "g.started"), "1767182400 "+ledgerHead+" "+ledgerBase+" pkg ops\n")
	writeStub(t, h.bin, "ssh", `shift; exec bash -c "$*"`)
	return h
}

func (h *ledgerHost) write(path, content string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ledgerHost) result() (string, int) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh"), "result", "g")
	cmd.Env = append(os.Environ(), "PATH="+h.bin+string(os.PathListSeparator)+os.Getenv("PATH"), "HEAVY_GATE_ROOT="+h.root)
	return exitOf(h.t, cmd)
}

func (h *ledgerHost) rounds() [][]string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, "gate-ledger.tsv"))
	if err != nil {
		h.t.Fatalf("no ledger: %v", err)
	}
	var rounds [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !strings.HasPrefix(line, "#") {
			rounds = append(rounds, strings.Split(line, "\t"))
		}
	}
	return rounds
}

func TestTheGateLedgerKeepsEachRoundOnce(t *testing.T) {
	h := newLedgerHost(t, "", "green")
	if out, code := h.result(); code != 0 {
		t.Fatalf("result exited %d on a clean round, want 0:\n%s", code, out)
	}
	if out, code := h.result(); code != 0 {
		t.Fatalf("a second result exited %d:\n%s", code, out)
	}
	rounds := h.rounds()
	if len(rounds) != 1 {
		t.Fatalf("two results of one round wrote %d ledger lines, want 1: %q", len(rounds), rounds)
	}
	r := rounds[0]
	if len(r) != 9 || r[0] != "g" || r[1] != ledgerHead || r[2] != ledgerBase || r[3] != "pkg,ops" ||
		r[4] != "2025-12-31T12:00:00Z" || !strings.HasSuffix(r[5], "Z") || r[6] != "GREEN" || r[7] != "0" || r[8] != "full" {
		t.Errorf("the ledger line is %q, want name, head, base, suites, start, end, GREEN, 0 GATE-BLIND lines and full", r)
	}
}

func TestTheGateLedgerKeepsARedRoundWithItsGateBlindLines(t *testing.T) {
	h := newLedgerHost(t, "--- FAIL: TestShared\n", "green")
	h.write(filepath.Join(h.root, "g-base-pkg", "pkg.fails"), "--- FAIL: TestShared\n")
	if out, code := h.result(); code == 0 {
		t.Fatalf("result exited 0 on a failure both sides share while CI passed the base:\n%s", out)
	}
	r := h.rounds()[0]
	if r[6] != "RED" || r[7] == "0" {
		t.Errorf("the ledger line is %q, want RED with its GATE-BLIND lines counted", r)
	}
}

func TestTheGateLedgerCountsAFailedChangelogCheckAsRed(t *testing.T) {
	h := newLedgerHost(t, "", "green")
	h.write(filepath.Join(h.root, "g.changelog"), "rc=1\nchangelog.d/x.fixed.md: no issue\n")
	if out, code := h.result(); code != 1 {
		t.Fatalf("result exited %d with a failed changelog check, want 1:\n%s", code, out)
	}
	if r := h.rounds()[0]; r[6] != "RED" {
		t.Errorf("the ledger line is %q, want RED", r)
	}
}

func TestTheGateLedgerRefusesARoundStartDidNotRecord(t *testing.T) {
	h := newLedgerHost(t, "", "green")
	if err := os.Remove(filepath.Join(h.root, "g.started")); err != nil {
		t.Fatal(err)
	}
	out, code := h.result()
	if code == 0 || !strings.Contains(out, "g.started") {
		t.Fatalf("result exited %d for a round with no start record, want an error naming it:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(h.root, "gate-ledger.tsv")); !os.IsNotExist(err) {
		t.Errorf("a round with no start record was written to the ledger (%v)", err)
	}
}

// A fast gate does not compare with the base, so the ledger says which kind each round was: the
// mode start wrote (<name>.mode), or full for a round with none.
func TestTheGateLedgerKeepsTheModeOfEachRound(t *testing.T) {
	for want, mode := range map[string]string{"fast": "fast\n", "full": ""} {
		t.Run(want, func(t *testing.T) {
			h := newLedgerHost(t, "", "green")
			if mode != "" {
				h.write(filepath.Join(h.root, "g.mode"), mode)
			}
			h.write(filepath.Join(h.root, "g.verdict"), "VERDICT GREEN\n")
			cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-record.sh"), h.root, "g", "0")
			if out, code := exitOf(t, cmd); code != 0 {
				t.Fatalf("gate-record.sh exited %d:\n%s", code, out)
			}
			if r := h.rounds()[0]; len(r) != 9 || r[8] != want {
				t.Errorf("the ledger line is %q, want the mode %s last", r, want)
			}
		})
	}
}
