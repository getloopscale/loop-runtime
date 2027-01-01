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

func TestCellStateReadsEachObjectInTheWorkloadsNamespaceAndKeepsAFailedRead(t *testing.T) {
	w := Workload{Cell: "cell-1", Namespace: "ns-a", Name: "app-a", UID: "uid-a"}
	var calls [][]string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, args)
		if strings.Contains(strings.Join(args, " "), "horizontalpodautoscalers") {
			return "", errors.New("the server is gone")
		}
		return "read " + args[5], nil
	}
	got := cellState(context.Background(), kubectl, w)
	if len(calls) != 4 {
		t.Fatalf("reads = %d, want 4: %v", len(calls), calls)
	}
	for _, c := range calls {
		if strings.Join(c[:4], " ") != "--context cell-1 -n ns-a" {
			t.Errorf("read %v is not scoped to the workload's cell and namespace", c)
		}
	}
	for _, want := range []string{
		"EnvironmentRelease status: read environmentreleases.runtime.getloopscale.com",
		"ScaledObjects: read scaledobjects.keda.sh",
		"HPAs: unread: the server is gone",
		"Deployment: read deployment",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("cell state lacks %q:\n%s", want, got)
		}
	}
	if !strings.Contains(strings.Join(calls[3], " "), "deployment app-a") {
		t.Errorf("the Deployment read is not of %s: %v", w.Name, calls[3])
	}
}

func TestAppScaleCountsTheReadyPodsOfEveryInstanceOfTheApp(t *testing.T) {
	var args []string
	kubectl := func(_ context.Context, a ...string) (string, error) {
		args = a
		return `{"items":[
			{"metadata":{},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
			{"metadata":{},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
			{"metadata":{"deletionTimestamp":"2027-01-01T00:00:00Z"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
			{"metadata":{},"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}`, nil
	}
	got, err := AppScale(context.Background(), kubectl, "cell-1", "ns-a", "app")
	if err != nil {
		t.Fatal(err)
	}
	if got.Ready != 2 || got.UID != AppScaleID("ns-a", "app") {
		t.Fatalf("AppScale = %+v, want 2 Ready pods under %q", got, AppScaleID("ns-a", "app"))
	}
	if joined := strings.Join(args, " "); !strings.Contains(joined, "--context cell-1 -n ns-a get pods -l runtime.getloopscale.com/app-name=app") {
		t.Fatalf("the read is not of the app's pods in its namespace: %s", joined)
	}
	if _, err := AppScale(context.Background(), func(context.Context, ...string) (string, error) { return "", errors.New("gone") }, "cell-1", "ns-a", "app"); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("a failed read: %v, want its error", err)
	}
}
