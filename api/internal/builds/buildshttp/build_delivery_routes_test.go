// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type recordingHosts struct {
	steps *[]string
	apps  []ports.DeployedApp
	env   string
	err   error
}

func (r *recordingHosts) AuthorizeAppRoutes(_ context.Context, _, project, envName string, apps []ports.DeployedApp) error {
	*r.steps = append(*r.steps, "hosts")
	r.apps, r.env = apps, project+"/"+envName
	return r.err
}

type orderedEnsurer struct{ steps *[]string }

func (e orderedEnsurer) EnsureEnvironment(context.Context, string, string, string) error {
	*e.steps = append(*e.steps, "environment")
	return nil
}

func TestADeployAuthorizesTheHostsOfItsAppsAfterTheEnvironmentExists(t *testing.T) {
	var steps []string
	hosts := &recordingHosts{steps: &steps}
	h := NewBuildHandler(submittingOrch(), slog.Default()).WithEnvironmentEnsurer(orderedEnsurer{&steps}).WithDeliveryRoutes(hosts)

	w := postBuild(h, `{"project_id":"shop","environment":"staging","apps":[{"name":"web","path":"apps/web"},{"name":"jobs","type":"worker","path":"apps/jobs"}]}`)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if !slices.Equal(steps, []string{"environment", "hosts"}) {
		t.Errorf("steps = %v, want the environment ensured before its hosts are authorized", steps)
	}
	want := []ports.DeployedApp{{Name: "web"}, {Name: "jobs", Type: "worker"}}
	if hosts.env != "shop/staging" || !slices.Equal(hosts.apps, want) {
		t.Errorf("authorized %s %v, want shop/staging %v", hosts.env, hosts.apps, want)
	}
}

func TestADeployWhoseHostsCannotBeAuthorizedIsRefusedBeforeTheBuild(t *testing.T) {
	var steps []string
	orch := submittingOrch()
	h := NewBuildHandler(orch, slog.Default()).WithDeliveryRoutes(&recordingHosts{steps: &steps, err: errors.New("tenant write conflicts")})

	w := postBuild(h, validBuildBody)

	if w.Code != http.StatusInternalServerError || codeOf(t, w) != "ENV_PROVISION_FAILED" {
		t.Fatalf("want 500 ENV_PROVISION_FAILED, got %d %s", w.Code, w.Body.String())
	}
	if len(orch.submitted) != 0 {
		t.Errorf("the build was submitted %d times after the hosts were refused", len(orch.submitted))
	}
}
