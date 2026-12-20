// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellusage

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

type cells []string

func (c cells) ListCells(context.Context) ([]placement.CellConfig, error) {
	out := make([]placement.CellConfig, 0, len(c))
	for _, id := range c {
		out = append(out, placement.CellConfig{CellID: id})
	}
	return out, nil
}

type clients map[string]kubernetes.Interface

func (c clients) ClientFor(_ context.Context, cellID string) (kubernetes.Interface, error) {
	if k, ok := c[cellID]; ok {
		return k, nil
	}
	return nil, errors.New("unreachable cell")
}
func (c clients) Invalidate(string) {}

func node(name, cpu string, pods int64, ready, unschedulable bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(cpu),
				corev1.ResourcePods: *resource.NewQuantity(pods, resource.DecimalSI),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func pod(ns, name, nodeName, cpu string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
			}},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// A sample reads what the cell's ready, schedulable nodes offer and what its
// pods ask: bound pods are requested CPU and use pod slots, pods with no node
// are pending demand, and finished pods count for nothing.
func TestSampleMeasuresNodesAndPods(t *testing.T) {
	k := fake.NewSimpleClientset(
		node("a", "1930m", 29, true, false),
		node("b", "1930m", 29, true, false),
		node("cordoned", "1930m", 29, true, true),
		node("notready", "1930m", 29, false, false),
		pod("tn-1", "web", "a", "500m", corev1.PodRunning),
		pod("tn-1", "worker", "b", "250m", corev1.PodRunning),
		pod("tn-2", "web", "", "1", corev1.PodPending),
		pod("tn-2", "job", "a", "2", corev1.PodSucceeded),
		pod("tn-3", "crash", "b", "2", corev1.PodFailed),
	)
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	s := NewSampler(cells{"cell-0"}, clients{"cell-0": k}, quiet).WithClock(func() time.Time { return now })

	s.SampleOnce(context.Background())

	got, err := s.CellUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := placement.CellUsage{
		AllocatableCPUMillis: 3860,
		RequestedCPUMillis:   750,
		PendingCPUMillis:     1000,
		AllocatablePods:      58,
		ScheduledPods:        2,
		SampledAt:            now,
	}
	if got["cell-0"] != want {
		t.Fatalf("usage = %+v\nwant   %+v", got["cell-0"], want)
	}
}

// A cell that cannot be read keeps its last sample, which then ages past the
// engine's bound: placement falls back rather than compare a stale number.
func TestSampleKeepsTheLastSampleOfACellItCannotRead(t *testing.T) {
	k := fake.NewSimpleClientset(node("a", "2", 10, true, false))
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cl := clients{"cell-0": k}
	s := NewSampler(cells{"cell-0", "cell-1"}, cl, quiet).WithClock(func() time.Time { return now })
	s.SampleOnce(context.Background())

	delete(cl, "cell-0")
	now = now.Add(time.Minute)
	s.SampleOnce(context.Background())

	got, _ := s.CellUsage(context.Background())
	if got["cell-0"].SampledAt != now.Add(-time.Minute) {
		t.Fatalf("cell-0 sampled at %s; want the first sample kept", got["cell-0"].SampledAt)
	}
	if _, ok := got["cell-1"]; ok {
		t.Fatal("cell-1 was never read and has a sample")
	}
}

// The snapshot is a copy: a caller cannot change the sampler's state.
func TestCellUsageReturnsACopy(t *testing.T) {
	s := NewSampler(cells{"cell-0"}, clients{"cell-0": fake.NewSimpleClientset()}, quiet)
	s.SampleOnce(context.Background())
	got, _ := s.CellUsage(context.Background())
	delete(got, "cell-0")
	again, _ := s.CellUsage(context.Background())
	if _, ok := again["cell-0"]; !ok {
		t.Fatal("deleting from the snapshot removed the sampler's sample")
	}
}
