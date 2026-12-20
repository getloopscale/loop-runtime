// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellusage samples each cell's compute for load-aware placement
// (getloopscale/loop-runtime#980): what the cell's nodes offer and what its
// pods request, read from the cell's own Kubernetes API.
package cellusage

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/component-helpers/resource"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// CellLister lists the connected cells (placement.DynamicRouter in production).
type CellLister interface {
	ListCells(ctx context.Context) ([]placement.CellConfig, error)
}

// ClientProvider resolves a cell's Kubernetes client from its
// ClusterCredential (metering.SecretCellClientProvider in production).
type ClientProvider interface {
	ClientFor(ctx context.Context, cellID string) (kubernetes.Interface, error)
	// Invalidate drops a cached client the cell rejected.
	Invalidate(cellID string)
}

// unfinishedPods selects the pods that still hold or want resources.
const unfinishedPods = "status.phase!=Succeeded,status.phase!=Failed"

// Sampler keeps the latest usage sample of each connected cell. It implements
// placement.CellUsageSource. A cell it cannot read keeps its previous sample,
// which ages until the engine stops trusting it.
type Sampler struct {
	cells   CellLister
	clients ClientProvider
	logger  *slog.Logger
	now     func() time.Time

	mu      sync.RWMutex
	samples map[string]placement.CellUsage
}

var _ placement.CellUsageSource = (*Sampler)(nil)

// NewSampler builds a sampler over the connected cells and their clients.
func NewSampler(cells CellLister, clients ClientProvider, logger *slog.Logger) *Sampler {
	return &Sampler{
		cells:   cells,
		clients: clients,
		logger:  logger.With("component", "cell-usage-sampler"),
		now:     time.Now,
		samples: map[string]placement.CellUsage{},
	}
}

// WithClock sets the clock the samples are stamped with (tests).
func (s *Sampler) WithClock(now func() time.Time) *Sampler {
	s.now = now
	return s
}

// Run samples every interval until ctx ends, starting at once.
func (s *Sampler) Run(ctx context.Context, interval time.Duration) {
	s.SampleOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.SampleOnce(ctx)
		}
	}
}

// SampleOnce reads every connected cell once. A cell that fails is logged and
// keeps its previous sample.
func (s *Sampler) SampleOnce(ctx context.Context) {
	cells, err := s.cells.ListCells(ctx)
	if err != nil {
		s.logger.Warn("list cells failed; usage samples not refreshed", "error", err)
		return
	}
	for _, cell := range cells {
		usage, err := s.sample(ctx, cell.CellID)
		if err != nil {
			s.logger.Warn("cell usage sample failed; keeping the previous one", "cell_id", cell.CellID, "error", err)
			continue
		}
		s.mu.Lock()
		s.samples[cell.CellID] = usage
		s.mu.Unlock()
	}
}

// CellUsage returns a copy of the latest samples.
func (s *Sampler) CellUsage(context.Context) (map[string]placement.CellUsage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]placement.CellUsage, len(s.samples))
	for id, u := range s.samples {
		out[id] = u
	}
	return out, nil
}

func (s *Sampler) sample(ctx context.Context, cellID string) (placement.CellUsage, error) {
	client, err := s.clients.ClientFor(ctx, cellID)
	if err != nil {
		return placement.CellUsage{}, fmt.Errorf("resolve client: %w", err)
	}
	usage := placement.CellUsage{SampledAt: s.now()}

	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		s.invalidateOnAuth(cellID, err)
		return placement.CellUsage{}, fmt.Errorf("list nodes: %w", err)
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Spec.Unschedulable || !nodeReady(n) {
			continue
		}
		usage.AllocatableCPUMillis += n.Status.Allocatable.Cpu().MilliValue()
		usage.AllocatablePods += n.Status.Allocatable.Pods().Value()
	}

	pods, err := client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: unfinishedPods})
	if err != nil {
		s.invalidateOnAuth(cellID, err)
		return placement.CellUsage{}, fmt.Errorf("list pods: %w", err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		requests := resource.PodRequests(p, resource.PodResourcesOptions{})
		cpu := requests.Cpu().MilliValue()
		if p.Spec.NodeName == "" {
			usage.PendingCPUMillis += cpu
			continue
		}
		usage.RequestedCPUMillis += cpu
		usage.ScheduledPods++
	}
	return usage, nil
}

func (s *Sampler) invalidateOnAuth(cellID string, err error) {
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		s.clients.Invalidate(cellID)
	}
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
