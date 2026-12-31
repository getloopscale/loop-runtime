// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellretirement

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
)

// Interval is how often the loop reads the cell's registrations.
const Interval = 10 * time.Second

// Loop steps the retirement of every registration of the platform namespace with a tombstone,
// on the replica that leads the release operator. It reads the registrations from the API
// server on each pass, so it needs no watch and no cache.
type Loop struct {
	Reader    client.Reader
	Namespace string
	Retirer   *Retirer
	Log       logr.Logger
}

var _ manager.LeaderElectionRunnable = (*Loop)(nil)

func (l *Loop) NeedLeaderElection() bool { return true }

// Start runs passes until ctx ends. A pass that finds a later leader's generation stops the
// loop with that error, and the manager with it: this replica no longer leads.
func (l *Loop) Start(ctx context.Context) error {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		if err := l.Pass(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Pass steps each registration with a tombstone once. A failure of one environment is logged
// and the others go on, but for a stale generation, which it returns.
func (l *Loop) Pass(ctx context.Context) error {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := l.Reader.List(ctx, &regs, client.InNamespace(l.Namespace)); err != nil {
		l.Log.Error(err, "list the cell's registrations")
		return nil
	}
	for i := range regs.Items {
		reg := &regs.Items[i]
		if reg.Spec.Tombstone == nil {
			continue
		}
		out, err := l.Retirer.Step(ctx, reg)
		switch {
		case errors.Is(err, barrier.ErrStaleGeneration):
			return err
		case err != nil:
			l.Log.Error(err, "step the retirement", "registration", reg.Name, "environment", reg.Spec.Identity.EnvironmentUID)
		case out.Phase != envdeletion.PhaseDeleted:
			l.Log.Info("retirement pending", "registration", reg.Name, "environment", reg.Spec.Identity.EnvironmentUID,
				"reason", out.Reason, "message", out.Message)
		}
	}
	return nil
}
