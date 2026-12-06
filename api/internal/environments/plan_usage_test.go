// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type fixedEnvironments struct {
	entries []ports.EnvironmentEntry
	err     error
}

func (f fixedEnvironments) ListEnvironments(context.Context, string) ([]ports.EnvironmentEntry, error) {
	return f.entries, f.err
}

func TestPermanentEnvironments_CountsAnEnvironmentThatWasNeverDeployed(t *testing.T) {
	usage := PlanUsageFromEnvironments(fixedEnvironments{entries: []ports.EnvironmentEntry{
		{Name: "production"},                    // the legacy entry with no project
		{Name: "production", Project: "web"},    // deployed
		{Name: "preview", Project: "web"},       // the preview slot
		{Name: "preview-pr-7", Project: "web"},  // a pull request preview
		{Name: "qa", Project: "web"},            // created, nothing deployed to it
		{Name: "production", Project: "worker"}, // another project
	}})

	got, err := usage.PermanentEnvironments(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("PermanentEnvironments: %v", err)
	}
	if got != 3 {
		t.Errorf("permanent environments = %d, want 3 (web/production, web/qa, worker/production)", got)
	}
}

func TestPermanentEnvironments_ReturnsTheListError(t *testing.T) {
	boom := errors.New("tenant CR unreadable")
	usage := PlanUsageFromEnvironments(fixedEnvironments{err: boom})

	if _, err := usage.PermanentEnvironments(context.Background(), "tenant-1"); !errors.Is(err, boom) {
		t.Errorf("error = %v, want the list error so the gate fails closed", err)
	}
}

// #257: the plan's environment limit is per project and leaves out production, which every
// project has. A Starter tenant (limit 1) with web/production can create one more environment
// in web; the environments of another project do not count against web.
func TestEnvironmentsBeyondProduction_CountsOneProjectWithoutProduction(t *testing.T) {
	usage := PlanUsageFromEnvironments(fixedEnvironments{entries: []ports.EnvironmentEntry{
		{Name: "production"},
		{Name: "production", Project: "web"},
		{Name: "preview", Project: "web"},
		{Name: "preview-pr-7", Project: "web"},
		{Name: "qa", Project: "web"},
		{Name: "production", Project: "worker"},
		{Name: "staging", Project: "worker"},
	}})

	got, err := usage.EnvironmentsBeyondProduction(context.Background(), "tenant-1", "web")
	if err != nil {
		t.Fatalf("EnvironmentsBeyondProduction: %v", err)
	}
	if got != 1 {
		t.Errorf("environments of web beyond production = %d, want 1 (qa)", got)
	}
	if got, _ := usage.EnvironmentsBeyondProduction(context.Background(), "tenant-1", "api"); got != 0 {
		t.Errorf("a project with no environments counts %d, want 0", got)
	}
}
