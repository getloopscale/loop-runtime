// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

func TestBarrierEntriesAreDisabledAndJudgedByTheRegisteredWebhooks(t *testing.T) {
	names, err := webhookNames(barrierRegistrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	got, err := withBarrierOff(map[string]alertsignals.Unseen{`up`: {Reason: "kept"}}, barrierRegistrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[`up`]; !ok {
		t.Error("an entry of the other list was dropped")
	}
	for _, selector := range []string{barrierReplicasSelector, barrierUnreachableSelector} {
		if got[selector].Disabled.Issue != barrierIssue {
			t.Errorf("%s: disabled by %q, want %s", selector, got[selector].Disabled.Issue, barrierIssue)
		}
	}
	running, err := nameMatcher(got[barrierUnreachableSelector].Disabled.Running)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !running.MatchString(n) {
			t.Errorf("the requests to %s do not tell that the barrier runs", n)
		}
		if other := "x" + n; running.MatchString(other) {
			t.Errorf("the requests to %s, which the barrier does not register, would tell that it runs", other)
		}
	}
}

func TestBarrierEntriesRefuseAWebhookTheAlertDoesNotCover(t *testing.T) {
	raw, err := os.ReadFile(barrierRegistrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	const registered = "name: barrier.runtime.getloopscale.com"
	if !strings.Contains(string(raw), registered) {
		t.Fatalf("%s no longer registers barrier.runtime.getloopscale.com", barrierRegistrationsFile)
	}
	renamed := filepath.Join(t.TempDir(), "registrations.yaml")
	if err := os.WriteFile(renamed, []byte(strings.Replace(string(raw), registered, "name: fence.runtime.getloopscale.com", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := withBarrierOff(nil, renamed); err == nil || !strings.Contains(err.Error(), "fence.runtime.getloopscale.com") {
		t.Errorf("a webhook the alert does not cover was accepted: %v", err)
	}
}

func TestBarrierEntriesAreNotExcusedTwice(t *testing.T) {
	if _, err := withBarrierOff(map[string]alertsignals.Unseen{barrierReplicasSelector: {Reason: "twice"}}, barrierRegistrationsFile); err == nil {
		t.Error("a barrier entry was accepted in both lists")
	}
}
