// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// A rollback target of the project itself whose release the release machine
// cannot move back to ACTIVE (CANCELLED, ARCHIVED) is refused before anything
// changes: no manifests are delivered, the active release stays ACTIVE and no
// rollback is recorded. The orchestrator used to deliver the target first and
// learn of the refusal only when it reactivated it, then deliver the active
// release again (#914).
//
//	DATABASE_URL=<loop_runtime> LOOP_RUNTIME_API_DATABASE_URL=<loop_runtime_api> \
//	LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run RollbackRefusesATargetThatCannotBeReactivated -v
func TestRollbackRefusesATargetThatCannotBeReactivated(t *testing.T) {
	for _, status := range []statemachine.ReleasePhase{statemachine.RPhCancelled, statemachine.RPhArchived} {
		for _, by := range []struct {
			name string
			body func(build, release string) map[string]string
		}{
			{"by release id", func(_, release string) map[string]string {
				return map[string]string{"environment": releaseHistoryEnv, "to_release_id": release}
			}},
			{"by build id", func(build, _ string) map[string]string {
				return map[string]string{"environment": releaseHistoryEnv, "build_id": build}
			}},
		} {
			t.Run(string(status)+" "+by.name, func(t *testing.T) {
				f := newReleaseHistoryFixture(t)
				f.createProject(t)
				targetBuild, target := f.deploy(t, status)
				_, current := f.deploy(t, statemachine.RPhActive)

				code, body := f.postRollback(t, by.body(targetBuild, target))

				if code < 400 || code >= 500 {
					t.Errorf("rollback to the %s release %s = %d %s; want a 4xx refusal", status, target, code, body)
				}
				if got := f.delivery.deliveredReleases(); len(got) != 0 {
					t.Errorf("the refused rollback delivered the manifests of releases %v; want none", got)
				}
				if st := f.releaseStatus(t, current); st != string(statemachine.RPhActive) {
					t.Errorf("the active release %s is %s after the refused rollback; want ACTIVE", current, st)
				}
				if st := f.releaseStatus(t, target); st != string(status) {
					t.Errorf("the target release %s is %s after the refused rollback; want it left %s", target, st, status)
				}
				if got := f.listRollbacks(t); len(got) != 0 {
					t.Errorf("the refused rollback was recorded as %v; want no record", got)
				}
			})
		}
	}
}
