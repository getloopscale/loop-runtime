// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

type fakeDeletions struct{ deleting map[string]bool }

func (f fakeDeletions) ProjectBeingDeleted(_ context.Context, tenantID, project, environment string) (bool, error) {
	return f.deleting[tenantID+"/"+project+"/"+environment] || f.deleting[tenantID+"/"+project+"/"], nil
}

// A deploy while the project, or the environment, is being deleted is refused with 409:
// a build that started after the deletion stopped the deploys would put back what the
// deletion removes (#1011).
func TestSubmitBuildIsRefusedWhileTheProjectIsBeingDeleted(t *testing.T) {
	for _, tc := range []struct{ name, deleting string }{
		{"whole project", "tn-1/web/"},
		{"this environment", "tn-1/web/production"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := newFakeBuildStoreOrch()
			orch := NewBuildOrchestrator(BuildOrchestratorDeps{
				BuildRegistry: allowingBuildRegistry{},
				RegistryURL:   testRegistryURL,
				Sources:       everySourceRecorded{},
				BuildStore:    bs, Locker: &fakeLockerContainer{},
				Workflow:   &fakeWorkflowSubmitterOrch{workflowID: "wf-1"},
				EventStore: &fakeEventStoreContainer{},
				Deletions:  fakeDeletions{deleting: map[string]bool{tc.deleting: true}},
			})

			_, err := orch.SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
				TenantID: "tn-1", ProjectID: "web", Environment: "production",
				Apps: []deploycontracts.AppSpec{{Name: "api", Type: "server", Port: 3000, Runtime: "node"}},
			})

			var lerr *loopruntimeerrors.LoopRuntimeError
			if !errors.As(err, &lerr) || errorshttp.Status(lerr) != http.StatusConflict || lerr.Code != "PROJECT_BEING_DELETED" {
				t.Fatalf("submit error %v: want 409 PROJECT_BEING_DELETED", err)
			}
			if len(bs.builds) != 0 {
				t.Errorf("%d builds created", len(bs.builds))
			}
		})
	}
}

// Another environment of the project still deploys while one is being deleted.
func TestSubmitBuildToAnotherEnvironmentGoesOn(t *testing.T) {
	bs := newFakeBuildStoreOrch()
	orch := NewBuildOrchestrator(BuildOrchestratorDeps{
		BuildRegistry: allowingBuildRegistry{},
		RegistryURL:   testRegistryURL,
		Sources:       everySourceRecorded{},
		BuildStore:    bs, Locker: &fakeLockerContainer{},
		Workflow:   &fakeWorkflowSubmitterOrch{workflowID: "wf-1"},
		EventStore: &fakeEventStoreContainer{},
		Deletions:  fakeDeletions{deleting: map[string]bool{"tn-1/web/preview": true}},
	})

	if _, err := orch.SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
		TenantID: "tn-1", ProjectID: "web", Environment: "production",
		Apps: []deploycontracts.AppSpec{{Name: "api", Type: "server", Port: 3000, Runtime: "node"}},
	}); err != nil {
		t.Fatalf("submit: %v", err)
	}
}
