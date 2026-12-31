// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func readyAt(uid string, ready int) ReplicaSample {
	return ReplicaSample{At: time.Unix(0, 0), Scale: WorkloadScale{UID: uid, Desired: ready, Ready: ready}}
}

func TestJudgeReplicaFloorPassesAWorkloadThatNeverWentBelowIt(t *testing.T) {
	samples := []ReplicaSample{readyAt("uid-a", 3), readyAt("uid-a", 4), readyAt("uid-a", 3)}
	if err := JudgeReplicaFloor(samples, "uid-a", 3); err != nil {
		t.Fatalf("a workload at 3 and 4 against a floor of 3: %v", err)
	}
}

func TestJudgeReplicaFloorFailsEveryMomentThatBrokeIt(t *testing.T) {
	cases := map[string]struct {
		sample ReplicaSample
		want   string
	}{
		"below the floor":    {readyAt("uid-a", 1), "1 ready, want at least 3"},
		"another Deployment": {readyAt("uid-b", 3), "UID uid-b, want uid-a"},
		"a read that failed": {ReplicaSample{At: time.Unix(0, 0), Err: errors.New("connection refused")}, "unread: connection refused"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := JudgeReplicaFloor([]ReplicaSample{readyAt("uid-a", 3), c.sample, readyAt("uid-a", 3)}, "uid-a", 3)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "1 of 3 samples") {
				t.Fatalf("got %v, want a failure naming %q in 1 of 3 samples", err, c.want)
			}
		})
	}
}

func TestJudgeReplicaFloorFailsAWatchWithNoSample(t *testing.T) {
	if err := JudgeReplicaFloor(nil, "uid-a", 3); err == nil {
		t.Fatal("a watch with no sample passed")
	}
}

func TestWatchReplicasKeepsEveryReadUntilStopped(t *testing.T) {
	var reads atomic.Int32
	w := WatchReplicas(context.Background(), func(context.Context) (WorkloadScale, error) {
		if reads.Add(1) == 2 {
			return WorkloadScale{}, errors.New("the second read failed")
		}
		return WorkloadScale{UID: "uid-a", Ready: 3}, nil
	}, time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for reads.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	samples := w.Stop()
	if len(samples) < 3 {
		t.Fatalf("the watch kept %d samples, want at least 3", len(samples))
	}
	if samples[1].Err == nil {
		t.Fatalf("the second sample hides the failed read: %+v", samples[1])
	}
	if after := len(w.Stop()); after != len(samples) {
		t.Fatalf("the watch went on after Stop: %d samples, then %d", len(samples), after)
	}
}
