// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func barrierKubectl(t *testing.T, pods string, zones map[string]string) Kubectl {
	return func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get pods -l app.kubernetes.io/name=loop-runtime-barrier"):
			return pods, nil
		case strings.Contains(joined, " get node "):
			for node, zone := range zones {
				if strings.Contains(joined, " get node "+node+" ") {
					return zone, nil
				}
			}
		}
		t.Fatalf("unexpected kubectl %s", joined)
		return "", nil
	}
}

func TestBarrierPods_ReadsEachPodsNodeZoneAndReadiness(t *testing.T) {
	kubectl := barrierKubectl(t, "b-1 n-a True\nb-2 n-b False\nb-3  \n", map[string]string{"n-a": "us-east-1a", "n-b": "us-east-1b"})
	got, err := BarrierPods(context.Background(), kubectl, "cell-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []BarrierPod{{"b-1", "n-a", "us-east-1a", true}, {"b-2", "n-b", "us-east-1b", false}, {"b-3", "", "", false}}
	if len(got) != len(want) {
		t.Fatalf("pods %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pod %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestCheckBarrierSpread_WantsEveryReplicaReadyOnItsOwnNode(t *testing.T) {
	spread := []BarrierPod{{"b-1", "n-a", "z-a", true}, {"b-2", "n-b", "z-b", true}, {"b-3", "n-c", "z-a", true}}
	if err := CheckBarrierSpread(spread, 3); err != nil {
		t.Errorf("three Ready pods on three nodes: %v", err)
	}
	for name, pods := range map[string][]BarrierPod{
		"two on one node":    {{"b-1", "n-a", "", true}, {"b-2", "n-a", "", true}, {"b-3", "n-c", "", true}},
		"one not Ready":      {{"b-1", "n-a", "", true}, {"b-2", "n-b", "", false}, {"b-3", "n-c", "", true}},
		"one Pending":        {{"b-1", "n-a", "", true}, {"b-2", "n-b", "", true}, {"b-3", "", "", false}},
		"fewer than desired": {{"b-1", "n-a", "", true}, {"b-2", "n-b", "", true}},
		"more than desired":  {{"b-1", "n-a", "", true}, {"b-2", "n-b", "", true}, {"b-3", "n-c", "", true}, {"b-4", "n-d", "", true}},
	} {
		if err := CheckBarrierSpread(pods, 3); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBarrierBudget_ReadsTheKeptAndHealthyPods(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if !strings.Contains(strings.Join(args, " "), "get poddisruptionbudget loop-runtime-barrier") {
			t.Fatalf("unexpected kubectl %v", args)
		}
		return "2 3", nil
	}
	kept, healthy, err := BarrierBudget(context.Background(), kubectl, "cell-1")
	if err != nil || kept != 2 || healthy != 3 {
		t.Errorf("BarrierBudget = %d, %d, %v; want 2, 3", kept, healthy, err)
	}
	for _, out := range []string{"", "2", "50% 3", "2 x"} {
		kubectl := func(context.Context, ...string) (string, error) { return out, nil }
		if _, _, err := BarrierBudget(context.Background(), kubectl, "cell-1"); err == nil {
			t.Errorf("BarrierBudget accepted %q", out)
		}
	}
}

func TestCheckExclusionRefusal_TellsTheBarrierDecidingFromTheBarrierDown(t *testing.T) {
	decided := errors.New(`kubectl --context cell-1 create configmap probe: exit status 1: error: failed to create configmap: admission webhook "objects.exclusive.runtime.getloopscale.com" denied the request: namespace barrier-probe belongs to an environment; only the operator creates in it`)
	if err := CheckExclusionRefusal(decided); err != nil {
		t.Errorf("the exclusion's refusal: %v", err)
	}
	down := errors.New(`Internal error occurred: failed calling webhook "objects.exclusive.runtime.getloopscale.com": failed to call webhook: context deadline exceeded`)
	if err := CheckExclusionRefusal(down); err == nil || !strings.Contains(err.Error(), "could not call the barrier") {
		t.Errorf("a barrier the API server cannot call: %v, want it named as down", err)
	}
	for name, err := range map[string]error{
		"admitted": nil,
		"another":  errors.New(`admission webhook "creates.cleanup.barrier.runtime.getloopscale.com" denied the request: no`),
		"rbac":     errors.New(`configmaps is forbidden: User "x" cannot create resource "configmaps"`),
	} {
		if CheckExclusionRefusal(err) == nil {
			t.Errorf("%s: taken for the exclusion's refusal", name)
		}
	}
}
