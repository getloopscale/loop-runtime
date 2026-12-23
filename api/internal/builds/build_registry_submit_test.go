// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/statemachine"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// recordingBuildRegistry records the repositories ensured and the credentials minted.
type recordingBuildRegistry struct {
	mu        sync.Mutex
	ensured   []string
	minted    []string
	ensureErr error
	mintErr   error
}

func (r *recordingBuildRegistry) EnsureRepository(_ context.Context, tenant string, projectRef naming.ProjectRef, app string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensured = append(r.ensured, tenant+"/"+string(projectRef)+"/"+app)
	return r.ensureErr
}

func (r *recordingBuildRegistry) PushCredential(_ context.Context, tenant string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.minted = append(r.minted, tenant)
	if r.mintErr != nil {
		return nil, r.mintErr
	}
	return []byte(`{"auths":{"registry.test":{"auth":"` + tenant + `"}}}`), nil
}

// capturingWorkflowSubmitter records the specs it was given.
type capturingWorkflowSubmitter struct {
	fakeWorkflowSubmitterOrch
	specs []deploycontracts.WorkflowSpec
}

func (c *capturingWorkflowSubmitter) Submit(ctx context.Context, spec deploycontracts.WorkflowSpec) (string, error) {
	c.specs = append(c.specs, spec)
	return c.fakeWorkflowSubmitterOrch.Submit(ctx, spec)
}

func registryOrchestrator(bs *fakeBuildStoreOrch, wf deploycontracts.WorkflowSubmitter, registry BuildRegistry) *BuildOrchestrator {
	return NewBuildOrchestrator(BuildOrchestratorDeps{
		RegistryURL:   testRegistryURL,
		Sources:       everySourceRecorded{},
		BuildStore:    bs,
		Locker:        &fakeLockerContainer{},
		Workflow:      wf,
		EventStore:    &fakeEventStoreContainer{},
		BuildRegistry: registry,
	})
}

func twoAppRequest() deploycontracts.SubmitBuildRequest {
	return deploycontracts.SubmitBuildRequest{
		TenantID: "tn-1", ProjectID: "proj-1", Environment: "production",
		Apps: []deploycontracts.AppSpec{
			{Name: "api", Type: "server", Port: 3000, Runtime: "node"},
			{Name: "worker", Type: "worker", Runtime: "node"},
		},
	}
}

// Before its workflow starts, a build has the repository of every app it builds, created
// under its tenant's session, and pushes with a credential of its own tenant.
func TestSubmitEnsuresEachAppsRepositoryAndCarriesTheTenantsCredential(t *testing.T) {
	registry := &recordingBuildRegistry{}
	wf := &capturingWorkflowSubmitter{fakeWorkflowSubmitterOrch: fakeWorkflowSubmitterOrch{workflowID: "wf-1"}}
	if _, err := registryOrchestrator(newFakeBuildStoreOrch(), wf, registry).SubmitBuild(context.Background(), twoAppRequest()); err != nil {
		t.Fatal(err)
	}
	want := []string{"tn-1/" + fakeProjectRef + "/api", "tn-1/" + fakeProjectRef + "/worker"}
	if strings.Join(registry.ensured, ",") != strings.Join(want, ",") {
		t.Errorf("ensured %v, want %v", registry.ensured, want)
	}
	if len(wf.specs) != 1 || !strings.Contains(string(wf.specs[0].RegistryConfig), `"auth":"tn-1"`) {
		t.Errorf("the workflow does not carry tn-1's credential: %+v", wf.specs)
	}
}

// A repository that cannot be ensured fails the build before its workflow starts: a push
// to a repository that does not exist would fail at the end of the build instead.
func TestSubmitFailsTheBuildWhenARepositoryCannotBeEnsured(t *testing.T) {
	bs := newFakeBuildStoreOrch()
	wf := &capturingWorkflowSubmitter{fakeWorkflowSubmitterOrch: fakeWorkflowSubmitterOrch{workflowID: "wf-1"}}
	_, err := registryOrchestrator(bs, wf, &recordingBuildRegistry{ensureErr: errors.New("AccessDenied")}).SubmitBuild(context.Background(), twoAppRequest())
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("err = %v", err)
	}
	if len(wf.specs) != 0 {
		t.Error("the workflow started without its repositories")
	}
	if bs.lastStatus["bld-gen-001"] != string(statemachine.BuildFailedEvent) {
		t.Errorf("build status %q, want FAILED", bs.lastStatus["bld-gen-001"])
	}
}

// A credential that cannot be minted fails the build before its workflow starts.
func TestSubmitFailsTheBuildWhenNoCredentialCanBeMinted(t *testing.T) {
	bs := newFakeBuildStoreOrch()
	wf := &capturingWorkflowSubmitter{fakeWorkflowSubmitterOrch: fakeWorkflowSubmitterOrch{workflowID: "wf-1"}}
	_, err := registryOrchestrator(bs, wf, &recordingBuildRegistry{mintErr: errors.New("token expires during the build")}).SubmitBuild(context.Background(), twoAppRequest())
	if err == nil || len(wf.specs) != 0 || bs.lastStatus["bld-gen-001"] != string(statemachine.BuildFailedEvent) {
		t.Errorf("err = %v, workflows %d, status %q", err, len(wf.specs), bs.lastStatus["bld-gen-001"])
	}
}

// An orchestrator wired with no build registry refuses to submit.
func TestSubmitWithNoBuildRegistryIsRefused(t *testing.T) {
	wf := &capturingWorkflowSubmitter{}
	_, err := registryOrchestrator(newFakeBuildStoreOrch(), wf, nil).SubmitBuild(context.Background(), twoAppRequest())
	if err == nil || len(wf.specs) != 0 {
		t.Errorf("err = %v, workflows %d", err, len(wf.specs))
	}
}
