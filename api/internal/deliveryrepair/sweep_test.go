// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryrepair_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deliveryrepair"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type store struct {
	envs    []string
	results map[string]ports.DeliveryRepair
	fail    map[string]error
	listErr error
	lists   []string // the after of each listing
	calls   []string
}

func (s *store) RepairCandidates(_ context.Context, after string, limit int) ([]string, error) {
	s.lists = append(s.lists, after)
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []string
	for _, e := range s.envs {
		if e > after && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *store) Repair(_ context.Context, env string) (ports.DeliveryRepair, error) {
	s.calls = append(s.calls, env)
	if err := s.fail[env]; err != nil {
		return ports.DeliveryRepair{}, err
	}
	if r, ok := s.results[env]; ok {
		return r, nil
	}
	return ports.DeliveryRepair{Outcome: ports.DeliveryRepairNothing}, nil
}

type metrics struct {
	redelivered []string
	rounds      []map[deliveryrepair.Unrepairable]int
	failed      int
}

func (m *metrics) Redelivered(reason string) { m.redelivered = append(m.redelivered, reason) }
func (m *metrics) Unrepairable(c map[deliveryrepair.Unrepairable]int) {
	m.rounds = append(m.rounds, c)
}
func (m *metrics) Failed() { m.failed++ }

func newSweep(s *store, m *metrics, batch int) (*deliveryrepair.Sweep, *bytes.Buffer) {
	var buf bytes.Buffer
	return &deliveryrepair.Sweep{Store: s, Metrics: m, Batch: batch,
		Logger: slog.New(slog.NewJSONHandler(&buf, nil))}, &buf
}

func pass(t *testing.T, sw *deliveryrepair.Sweep) {
	t.Helper()
	if err := sw.Pass(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}
}

// One pass takes one batch; the next goes on after it, and a short batch ends the round,
// so the pass after it starts from the first environment again.
func TestASweepTakesOneBatchPerPassAndStartsOverAfterARound(t *testing.T) {
	s := &store{envs: []string{"a", "b", "c"}}
	m := &metrics{}
	sw, _ := newSweep(s, m, 2)
	pass(t, sw)
	pass(t, sw)
	pass(t, sw)
	if got := strings.Join(s.lists, ","); got != ",b," {
		t.Fatalf("listings after %q, want after \"\", b, then \"\" again", got)
	}
	if got := strings.Join(s.calls, ","); got != "a,b,c,a,b" {
		t.Fatalf("repairs %q, want a,b then c then a,b", got)
	}
	if len(m.rounds) != 1 {
		t.Fatalf("%d rounds published, want 1 after the short batch", len(m.rounds))
	}
}

// A redelivery is counted by reason; an environment that needs a new revision or a
// compensation is counted for its round and logged once while it stays so.
func TestASweepCountsRedeliveriesAndReportsWhatItCannotRepair(t *testing.T) {
	stuck := ports.DeliveryRepair{Outcome: ports.DeliveryRepairNeedsCompensation, Reason: "OPERATION_FAILED", PlacementEpoch: 1, Revision: 4}
	s := &store{envs: []string{"a", "b"}, results: map[string]ports.DeliveryRepair{
		"a": {Outcome: ports.DeliveryRepairRedelivered, Reason: "RELEASE_MISSING", PlacementEpoch: 1, Revision: 2},
		"b": stuck,
	}}
	m := &metrics{}
	sw, logs := newSweep(s, m, 10)
	pass(t, sw)
	pass(t, sw)
	if strings.Join(m.redelivered, ",") != "RELEASE_MISSING,RELEASE_MISSING" {
		t.Fatalf("redeliveries %v, want one per pass", m.redelivered)
	}
	want := deliveryrepair.Unrepairable{Outcome: ports.DeliveryRepairNeedsCompensation, Reason: "OPERATION_FAILED"}
	if len(m.rounds) != 2 || m.rounds[0][want] != 1 || m.rounds[1][want] != 1 {
		t.Fatalf("rounds %v, want b counted in each", m.rounds)
	}
	if n := strings.Count(logs.String(), "needs a new revision or a compensation"); n != 1 {
		t.Fatalf("logged b %d times over two rounds, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), `"environment_uid":"b"`) || !strings.Contains(logs.String(), `"revision":4`) {
		t.Fatalf("the log does not name the environment and the key:\n%s", logs)
	}
	// Repaired by a new revision, b leaves the gauge; stuck again later, it is logged again.
	delete(s.results, "b")
	pass(t, sw)
	if m.rounds[2][want] != 0 {
		t.Fatalf("round after b was repaired = %v, want it gone", m.rounds[2])
	}
	s.results["b"] = stuck
	pass(t, sw)
	if n := strings.Count(logs.String(), "needs a new revision or a compensation"); n != 2 {
		t.Fatalf("logged b %d times, want again once it was stuck again", n)
	}
}

// A failed repair is counted and logged, and the pass goes on; a failed listing ends the
// pass with its error and is counted.
func TestASweepGoesOnPastAFailedRepair(t *testing.T) {
	s := &store{envs: []string{"a", "b"}, fail: map[string]error{"a": errors.New("connection reset")},
		results: map[string]ports.DeliveryRepair{"b": {Outcome: ports.DeliveryRepairRedelivered, Reason: "UID_DIVERGED"}}}
	m := &metrics{}
	sw, logs := newSweep(s, m, 10)
	pass(t, sw)
	if m.failed != 1 || len(m.redelivered) != 1 {
		t.Fatalf("failed %d, redelivered %v; want 1 and b's", m.failed, m.redelivered)
	}
	if !strings.Contains(logs.String(), "repair failed") {
		t.Fatalf("the failed repair is not logged:\n%s", logs)
	}
	s.listErr = errors.New("database down")
	if err := sw.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "database down") {
		t.Fatalf("pass with a failed listing = %v, want its error", err)
	}
	if m.failed != 2 {
		t.Fatalf("failed %d, want the listing counted", m.failed)
	}
}
