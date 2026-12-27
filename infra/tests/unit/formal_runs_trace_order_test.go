// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// formal/runs/check.sh accepts a mutant's counterexample only when it takes the configured
// steps in order (formal/runs/trace-order.sh), whatever other steps TLC interleaves.

// aheadBufferTrace is the shape of the counterexample of commands-without-ahead-rereported:
// both commands applied, the newer report arrives before the older one, then both
// acknowledgements, and the fact stays old.
func aheadBufferTrace(reports ...string) string {
	return aheadBufferTraceWithAcks(reports, "1", "2")
}

func aheadBufferTraceWithAcks(reports []string, acks ...string) string {
	lines := []string{
		"Error: Temporal property StopFactAccepted was violated.",
		"State 1: <Initial predicate>",
		"/\\ fact = 0",
		"State 2: <Read(q1) line 94, col 5 to line 100, col 78 of module RunCommands>",
		"State 3: <WriteStop line 151, col 5 to line 153, col 95 of module RunCommands>",
		"State 4: <Apply(1) line 174, col 5 to line 180, col 78 of module RunCommands>",
		"State 5: <Resend(q1) line 125, col 5 to line 127, col 87 of module RunCommands>",
		"State 6: <Apply(2) line 174, col 5 to line 180, col 78 of module RunCommands>",
	}
	n := 7
	for _, r := range reports {
		lines = append(lines, "State "+strconv.Itoa(n)+": <ReportArrive("+r+") line 206, col 5 to line 216, col 80 of module RunCommands>")
		n++
	}
	for _, g := range acks {
		lines = append(lines, "State "+strconv.Itoa(n)+": <AckArrive("+g+") line 184, col 5 to line 193, col 68 of module RunCommands>")
		n++
	}
	lines = append(lines, "State "+strconv.Itoa(n)+": Stuttering")
	return strings.Join(lines, "\n") + "\n"
}

func runTraceOrder(t *testing.T, trace, order string) (string, error) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "tlc.log")
	if err := os.WriteFile(log, []byte(trace), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", filepath.Join(repoRoot(), "formal", "runs", "trace-order.sh"), log, order).CombinedOutput()
	return string(out), err
}

const aheadBufferOrder = "ReportArrive(2),ReportArrive(1),AckArrive,AckArrive"

func TestFormalTraceOrderAcceptsTheStepsInOrderWithOthersBetween(t *testing.T) {
	if out, err := runTraceOrder(t, aheadBufferTrace("2", "1"), aheadBufferOrder); err != nil {
		t.Fatalf("a counterexample with the steps in order was refused: %v\n%s", err, out)
	}
}

func TestFormalTraceOrderRefusesTheStepsOutOfOrder(t *testing.T) {
	out, err := runTraceOrder(t, aheadBufferTrace("1", "2"), aheadBufferOrder)
	if err == nil {
		t.Fatal("a counterexample with the older report first was accepted")
	}
	if !strings.Contains(out, "ReportArrive(1)") {
		t.Errorf("the refusal does not name the missing step:\n%s", out)
	}
}

func TestFormalTraceOrderRefusesAMissingStep(t *testing.T) {
	if _, err := runTraceOrder(t, aheadBufferTrace("2"), aheadBufferOrder); err == nil {
		t.Fatal("a counterexample without the older report was accepted")
	}
}

func TestFormalTraceOrderMatchesAStepWithoutArgumentsToAnyArguments(t *testing.T) {
	if out, err := runTraceOrder(t, aheadBufferTraceWithAcks([]string{"2", "1"}, "2", "1"), aheadBufferOrder); err != nil {
		t.Fatalf("acknowledgements in the other order were refused: %v\n%s", err, out)
	}
	if _, err := runTraceOrder(t, aheadBufferTraceWithAcks([]string{"2", "1"}, "1"), aheadBufferOrder); err == nil {
		t.Fatal("a counterexample with one acknowledgement was accepted")
	}
	if _, err := runTraceOrder(t, aheadBufferTrace("2", "1"), "ReportArrive(2),ReportArrive(1),AckArrive(2),AckArrive(1)"); err == nil {
		t.Fatal("a step with arguments matched other arguments")
	}
}
