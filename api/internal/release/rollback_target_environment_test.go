// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// A release of another environment or project is not a rollback target. On
// staging a rollback of production took the release a promote had created in
// preview: the manifests were delivered and the rollback then failed on the
// state of that release, which was ACTIVE in its own environment. A project
// deleted and recreated under the same name keeps the name and changes the
// project row, so a release of the deleted project is refused too (#909).
func TestRollback_RefusesATargetOutsideTheEnvironment(t *testing.T) {
	current, previous := "prj-current", "prj-deleted"
	for name, target := range map[string]*db.Release{
		"another environment":                  {ID: "rel-other", TenantID: "tn-1", ProjectID: "proj-1", ProjectRef: &current, Environment: "preview", Status: string(statemachine.ReleaseActive)},
		"another project":                      {ID: "rel-other", TenantID: "tn-1", ProjectID: "proj-2", ProjectRef: &current, Environment: "production", Status: string(statemachine.ReleaseSuperseded)},
		"a deleted project of the same name":   {ID: "rel-other", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", Status: string(statemachine.ReleaseSuperseded)},
		"another project row of the same name": {ID: "rel-other", TenantID: "tn-1", ProjectID: "proj-1", ProjectRef: &previous, Environment: "production", Status: string(statemachine.ReleaseSuperseded)},
	} {
		t.Run(name, func(t *testing.T) {
			rs := newFakeRollbackReleaseStore()
			active := &db.Release{ID: "rel-3", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", Status: string(statemachine.ReleaseActive)}
			rs.releases[active.ID] = active
			rs.releases[target.ID] = target
			rs.activeByEnv["tn-1-proj-1-production"] = active
			delivery := &fakeDeliveryActivator{}
			orch := NewRollbackOrchestrator(RollbackOrchestratorDeps{
				Renderer: &fakeReleaseRenderer{},
				Releases: rs, EnvTargets: newFakeRollbackEnvTargetStore(), Locker: &fakeRollbackLocker{},
				Delivery: delivery, Logger: slog.Default(),
			})

			_, err := orch.Rollback(context.Background(), RollbackRequest{
				TenantID: "tn-1", ProjectID: "proj-1", ProjectRef: current, Environment: "production", ToReleaseID: target.ID,
			})
			orch.Wait()

			if !errors.Is(err, loopruntimeerrors.ErrReleaseNotFound) {
				t.Fatalf("err = %v, want ErrReleaseNotFound", err)
			}
			if active.Status != string(statemachine.ReleaseActive) {
				t.Errorf("the active release moved to %s", active.Status)
			}
			if delivery.rollbackCalled {
				t.Errorf("the manifests of %s were delivered; want nothing delivered for a refused target", delivery.lastReq.TargetRelease.ID)
			}
		})
	}
}
