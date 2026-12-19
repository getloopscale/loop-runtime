// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

func TestEveryFirstEventEntryIsALabelledCounterJudgedByItsFamily(t *testing.T) {
	if len(firstEventCounters) == 0 {
		t.Fatal("no entries to check")
	}
	kept := map[string]alertsignals.Unseen{`loop_runtime_rollbacks_total`: {Reason: "no rollback yet"}}
	got, err := withFirstEventCounters(kept)
	if err != nil {
		t.Fatal(err)
	}
	for selector, reason := range firstEventCounters {
		want, err := alertsignals.FirstEvent(selector, reason)
		if err != nil {
			t.Fatal(err)
		}
		if got[selector] != want {
			t.Errorf("%s: got %+v, want %+v", selector, got[selector], want)
		}
	}
	if _, ok := got[`loop_runtime_rollbacks_total`]; !ok {
		t.Error("an entry of the other list was dropped")
	}
	if len(kept) != 1 {
		t.Error("the other list itself changed")
	}
}

func TestAFirstEventEntryMayNotAlsoBeExcusedElsewhere(t *testing.T) {
	for selector := range firstEventCounters {
		if _, err := withFirstEventCounters(map[string]alertsignals.Unseen{selector: {Reason: "twice"}}); err == nil {
			t.Errorf("%s was accepted in both lists", selector)
		}
	}
}
