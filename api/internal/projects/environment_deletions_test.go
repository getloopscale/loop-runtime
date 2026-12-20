// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

type projectsByName map[string]string

func (p projectsByName) GetByName(_ context.Context, _, name string) (*ports.ProjectResult, error) {
	if id, ok := p[name]; ok {
		return &ports.ProjectResult{ID: id, Name: name}, nil
	}
	return nil, nil
}

type activeDeletions struct {
	recordingDeletions
	active []ports.ProjectDeletion
}

func (a *activeDeletions) ListActive(context.Context, string) ([]ports.ProjectDeletion, error) {
	return a.active, nil
}

// The environments route records the same deletion the project routes do, with the
// project's ID resolved from its name (#1031).
func TestEnvironmentDeletionsScheduleThroughTheProjectScheduler(t *testing.T) {
	store := &activeDeletions{}
	d := projects.EnvironmentDeletions{
		Scheduler: projects.DeletionScheduler{Store: store},
		Projects:  projectsByName{"web": "p-1"},
	}

	if _, err := d.ScheduleEnvironment(context.Background(), ports.ProjectDeletionRequest{TenantID: "tn-1", ProjectName: "web", Environment: "staging"}); err != nil {
		t.Fatal(err)
	}

	if len(store.got) != 1 {
		t.Fatalf("recorded %d deletions, want 1", len(store.got))
	}
	got := store.got[0]
	if got.ProjectID != "p-1" || got.Environment != "staging" || len(got.Environments) != 1 || got.Environments[0] != "staging" {
		t.Errorf("recorded %+v, want project p-1 and environment staging", got)
	}
}

func TestEnvironmentDeletionsRefuseAnUnknownProject(t *testing.T) {
	d := projects.EnvironmentDeletions{Scheduler: projects.DeletionScheduler{Store: &activeDeletions{}}, Projects: projectsByName{}}

	_, err := d.ScheduleEnvironment(context.Background(), ports.ProjectDeletionRequest{TenantID: "tn-1", ProjectName: "web", Environment: "staging"})

	var lrErr *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lrErr) || lrErr.Code != "PROJECT_NOT_FOUND" {
		t.Fatalf("want PROJECT_NOT_FOUND, got %v", err)
	}
}

// Only a deletion of that environment counts: a deletion of the whole project, or of
// another environment, is not the one a repeated environment DELETE answers.
func TestEnvironmentDeletionsFindTheRunningDeletionOfTheEnvironment(t *testing.T) {
	store := &activeDeletions{active: []ports.ProjectDeletion{
		{ID: "whole", ProjectName: "web"},
		{ID: "other", ProjectName: "web", Environment: "qa"},
		{ID: "this", ProjectName: "web", Environment: "staging"},
	}}
	d := projects.EnvironmentDeletions{Scheduler: projects.DeletionScheduler{Store: store}, Projects: projectsByName{}}

	got, err := d.ActiveEnvironment(context.Background(), "tn-1", "web", "staging")
	if err != nil || got == nil || got.ID != "this" {
		t.Fatalf("got %+v, %v; want the deletion of web/staging", got, err)
	}
	none, err := d.ActiveEnvironment(context.Background(), "tn-1", "web", "preview")
	if err != nil || none != nil {
		t.Errorf("got %+v, %v for an environment with no deletion", none, err)
	}
}
