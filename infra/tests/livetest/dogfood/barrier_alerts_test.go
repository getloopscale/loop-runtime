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

// cell-1 serves the barrier (#1538): its Deployment's replicas are a series like any other,
// so LoopRuntimeBarrierReplicasLow needs no excuse. The rejection counter of
// LoopRuntimeBarrierUnreachable starts at the first request the API server cannot send to a
// barrier webhook, so it is excused while the barrier is healthy, on the evidence of the API
// server's requests to the webhooks the registrations file names, and to no other.
func TestBarrierEntriesExcuseOnlyTheUnreachableCounterOnTheRequestsToTheBarrier(t *testing.T) {
	names, err := webhookNames(barrierRegistrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	got, err := withBarrierServed(map[string]alertsignals.Unseen{`up`: {Reason: "kept"}}, barrierRegistrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[`up`]; !ok {
		t.Error("an entry of the other list was dropped")
	}
	if u, ok := got[barrierReplicasSelector]; ok {
		t.Errorf("the barrier's replicas are excused (%+v), but cell-1 runs it", u)
	}
	unreachable, ok := got[barrierUnreachableSelector]
	if !ok {
		t.Fatalf("the barrier's unreachable counter is not excused")
	}
	if unreachable.Disabled != (alertsignals.Disabled{}) {
		t.Errorf("the barrier's unreachable counter is disabled by %+v, but cell-1 runs the barrier", unreachable.Disabled)
	}
	if strings.TrimSpace(unreachable.Reason) == "" {
		t.Error("the unreachable counter is excused with no reason")
	}
	if !strings.HasPrefix(unreachable.Evidence, "apiserver_admission_webhook_request_total{") {
		t.Errorf("the unreachable counter's evidence is %s, want the API server's requests to the barrier", unreachable.Evidence)
	}
	evidence, err := nameMatcher(unreachable.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !evidence.MatchString(n) {
			t.Errorf("the requests to %s are not evidence that the API server calls the barrier", n)
		}
		if other := "x" + n; evidence.MatchString(other) {
			t.Errorf("the requests to %s, which the barrier does not register, would count as evidence", other)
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
	if _, err := withBarrierServed(nil, renamed); err == nil || !strings.Contains(err.Error(), "fence.runtime.getloopscale.com") {
		t.Errorf("a webhook the alert does not cover was accepted: %v", err)
	}
}

func TestBarrierEntriesAreNotExcusedTwice(t *testing.T) {
	if _, err := withBarrierServed(map[string]alertsignals.Unseen{barrierUnreachableSelector: {Reason: "twice"}}, barrierRegistrationsFile); err == nil {
		t.Error("a barrier entry was accepted in both lists")
	}
}
