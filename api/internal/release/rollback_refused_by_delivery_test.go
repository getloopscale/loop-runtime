// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// A rollback the delivery cannot carry is refused before any release changes state: the
// active release stays ACTIVE, nothing is delivered, and the caller gets the delivery's
// typed refusal (#1658).
func TestRollback_ADeliveryThatCannotRollBackIsAskedBeforeAnyReleaseMoves(t *testing.T) {
	rs := newFakeRollbackReleaseStore()
	active := &db.Release{
		ID: "rel-2", TenantID: "tn-1", ProjectID: "proj-1",
		Environment: "production", Status: string(statemachine.ReleaseActive), Apps: json.RawMessage(`[]`),
	}
	previous := &db.Release{
		ID: "rel-1", TenantID: "tn-1", ProjectID: "proj-1",
		Environment: "production", Status: string(statemachine.ReleaseSuperseded),
		GitCommit: "abc123", Apps: json.RawMessage(`[]`),
	}
	rs.releases["rel-2"], rs.releases["rel-1"] = active, previous
	rs.activeByEnv["tn-1-proj-1-production"] = active
	rs.previousByEnv["tn-1-proj-1-production"] = previous
	delivery := &fakeDeliveryActivator{refuseRollback: ports.ErrDeliveryOperationNotSupported}

	orch := NewRollbackOrchestrator(RollbackOrchestratorDeps{
		Renderer: &fakeReleaseRenderer{}, Releases: rs, EnvTargets: newFakeRollbackEnvTargetStore(),
		Locker: &fakeRollbackLocker{}, Delivery: delivery, Logger: slog.Default(),
	})
	_, err := orch.Rollback(context.Background(), RollbackRequest{
		TenantID: "tn-1", ProjectID: "proj-1", ProjectName: "my-proj", Environment: "production",
	})
	orch.Wait()

	if !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
		t.Fatalf("the rollback returned %v, want the delivery's refusal", err)
	}
	if len(rs.lastStatus) != 0 {
		t.Errorf("releases moved before the refusal: %v", rs.lastStatus)
	}
	if delivery.rollbackCalled {
		t.Error("the refused rollback was delivered")
	}
}
