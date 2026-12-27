// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package runresults

import (
	"context"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Deadlines is what the worker asks of the run store to count the output deadline.
type Deadlines interface {
	AwaitingOutput(ctx context.Context) ([]string, error)
	TickDeadline(ctx context.Context, runID string) (ports.WorkflowRun, error)
}

// workerBatch bounds the intents and outputs one pass takes.
const workerBatch = 100

// Work runs the service's passes every interval until ctx ends: the probe, the open
// intents, the collection, and the output deadline of every run awaiting its output. Each
// pass is safe to run on every replica at once: the store decides under the run's lock and
// the bucket under its conditional writes. A failed pass is logged and the next one tries
// again; nothing is skipped for good.
//
// interval must be shorter than the shortest slot of the deadline's clock (one second), so
// that a probe completes in every slot the deadline may count.
func (s *Service) Work(ctx context.Context, interval time.Duration, deadlines Deadlines) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.pass(ctx, deadlines)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) pass(ctx context.Context, deadlines Deadlines) {
	if err := s.Probe(ctx); err != nil {
		s.Logger.Error("run results: probe", "bucket", s.Bucket, "error", err)
	}
	if _, err := s.ResolveIntents(ctx, workerBatch); err != nil {
		s.Logger.Error("run results: resolve the open intents", "error", err)
	}
	if _, err := s.CollectOutputs(ctx, workerBatch); err != nil {
		s.Logger.Error("run results: collect the losing outputs", "error", err)
	}
	runs, err := deadlines.AwaitingOutput(ctx)
	if err != nil {
		s.Logger.Error("run results: list the runs awaiting their output", "error", err)
		return
	}
	for _, id := range runs {
		if _, err := deadlines.TickDeadline(ctx, id); err != nil {
			s.Logger.Error("run results: count the output deadline", "run_id", id, "error", err)
		}
	}
}
