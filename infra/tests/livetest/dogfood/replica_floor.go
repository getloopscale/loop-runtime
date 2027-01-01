// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ReplicaSample is one read of a workload by a ReplicaWatch: what the cell ran, or why it
// could not be read.
type ReplicaSample struct {
	At    time.Time
	Scale WorkloadScale
	Err   error
}

// ReplicaWatch reads a workload at a fixed interval until it is stopped, so a step can judge
// every moment of a change and not only where it ends.
type ReplicaWatch struct {
	stop    context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	samples []ReplicaSample
}

// WatchReplicas starts reading the workload through read every interval, the first read at
// once. The watch ends when Stop is called or ctx ends.
func WatchReplicas(ctx context.Context, read func(context.Context) (WorkloadScale, error), interval time.Duration) *ReplicaWatch {
	ctx, stop := context.WithCancel(ctx)
	w := &ReplicaWatch{stop: stop, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			scale, err := read(ctx)
			if ctx.Err() != nil {
				return
			}
			w.mu.Lock()
			w.samples = append(w.samples, ReplicaSample{At: time.Now(), Scale: scale, Err: err})
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return w
}

// Stop ends the watch and returns every sample it took, in order.
func (w *ReplicaWatch) Stop() []ReplicaSample {
	w.stop()
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]ReplicaSample(nil), w.samples...)
}

// JudgeReplicaFloor fails when any sample shows the workload below floor Ready replicas, on a
// Deployment other than uid, or could not be read: a read that failed is a moment nobody saw,
// so it counts against the step. A watch with no sample proves nothing and fails too.
func JudgeReplicaFloor(samples []ReplicaSample, uid string, floor int) error {
	if len(samples) == 0 {
		return errors.New("the replica watch took no sample")
	}
	var faults []string
	for _, s := range samples {
		at := s.At.UTC().Format("15:04:05.000")
		switch {
		case s.Err != nil:
			faults = append(faults, fmt.Sprintf("%s: unread: %v", at, s.Err))
		case s.Scale.UID != uid:
			faults = append(faults, fmt.Sprintf("%s: the Deployment has UID %s, want %s", at, s.Scale.UID, uid))
		case s.Scale.Ready < floor:
			faults = append(faults, fmt.Sprintf("%s: %d ready, want at least %d (%s)", at, s.Scale.Ready, floor, s.Scale))
		}
	}
	if len(faults) == 0 {
		return nil
	}
	shown := faults
	if len(shown) > 5 {
		shown = shown[:5]
	}
	return fmt.Errorf("%d of %d samples broke the floor of %d ready replicas on %s; first: %s",
		len(faults), len(samples), floor, uid, strings.Join(shown, "; "))
}

// cellState is what the cell holds for the environment of w, read for a failure report: the
// EnvironmentRelease's status (the reason a revision does not go on is on its components),
// the ScaledObjects and HPAs, and the Deployment's replicas, annotations and field managers.
// A read that fails says why in place of its output.
func cellState(ctx context.Context, kubectl Kubectl, w Workload) string {
	reads := []struct {
		what string
		args []string
	}{
		{"EnvironmentRelease status", []string{"get", "environmentreleases.runtime.getloopscale.com", cellReleaseName, "-o", "jsonpath={.spec.revision} {.status}"}},
		{"ScaledObjects", []string{"get", "scaledobjects.keda.sh", "-o", "jsonpath={range .items[*]}{.metadata.name} {.metadata.annotations} {.spec.minReplicaCount}-{.spec.maxReplicaCount} {.status.conditions}{\"\\n\"}{end}"}},
		{"HPAs", []string{"get", "horizontalpodautoscalers", "-o", "jsonpath={range .items[*]}{.metadata.name} {.status}{\"\\n\"}{end}"}},
		{"Deployment", []string{"get", "deployment", w.Name, "-o", "jsonpath={.spec.replicas} {.metadata.annotations} {.status} managers={.metadata.managedFields[*].manager}"}},
	}
	var out strings.Builder
	for _, r := range reads {
		got, err := kubectl(ctx, append([]string{"--context", w.Cell, "-n", w.Namespace}, r.args...)...)
		if err != nil {
			got = "unread: " + err.Error()
		}
		fmt.Fprintf(&out, "%s: %s\n", r.what, got)
	}
	return out.String()
}

// AppScale reads what the cell serves of app in namespace, whichever workload instance runs
// it: its Ready pods, none being deleted (ReadyAppPods). A revision that gets a workload root
// of its own starts a second instance beside the one it replaces and retires the old one once
// confirmed, so a floor across that switch is judged on the app, not on one Deployment. The
// sample's UID is AppScaleID, the same for every read of the app.
func AppScale(ctx context.Context, kubectl Kubectl, cell, namespace, app string) (WorkloadScale, error) {
	ready, err := ReadyAppPods(ctx, kubectl, cell, namespace, app)
	if err != nil {
		return WorkloadScale{}, fmt.Errorf("read the Ready pods of app %s in %s on %s: %w", app, namespace, cell, err)
	}
	return WorkloadScale{UID: AppScaleID(namespace, app), Desired: ready, Ready: ready}, nil
}

// AppScaleID is the UID of every AppScale sample of app in namespace.
func AppScaleID(namespace, app string) string { return "app " + namespace + "/" + app }
