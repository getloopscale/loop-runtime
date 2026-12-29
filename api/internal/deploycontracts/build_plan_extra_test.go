// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// TestCreateBuildPlan_UserDockerfileIgnored_D4_Subpath locks the D4 invariant
// for a monorepo subpath app: even with Build="dockerfile" + a user Dockerfile
// + a non-root Path, the resolved DockerfilePath is the platform-canonical
// path (single app → /workspace/Dockerfile) and the context is the whole
// workspace — never the user subpath. This is the exact vector F-dom-1 flagged.
func TestCreateBuildPlan_UserDockerfileIgnored_D4_Subpath(t *testing.T) {
	units := []AppUnit{
		{
			Name:       "api",
			Type:       "server",
			Port:       3000,
			Path:       "services/api",
			Runtime:    "node",
			Build:      "dockerfile",
			Dockerfile: "Dockerfile.prod",
		},
	}

	plan := mustPlan(t, units)

	if plan.Apps[0].DockerfilePath != "/workspace/Dockerfile" {
		t.Errorf("DockerfilePath = %q, want /workspace/Dockerfile (user Dockerfile/subpath must be ignored — D4)", plan.Apps[0].DockerfilePath)
	}
	if plan.Apps[0].ContextPath != "/workspace" {
		t.Errorf("ContextPath = %q, want /workspace (canonical build never uses the user subpath — D4)", plan.Apps[0].ContextPath)
	}
}

func TestCreateBuildPlan_MultiApp_DockerfileNaming(t *testing.T) {
	units := []AppUnit{
		{Name: "api", Type: "server", Port: 3000, Path: ".", Runtime: "node", Build: "buildpack"},
		{Name: "worker", Type: "worker", Path: ".", Runtime: "node", Build: "buildpack"},
	}

	plan := mustPlan(t, units)

	if len(plan.Apps) != 2 {
		t.Fatalf("expected 2 apps, got %d", len(plan.Apps))
	}
	// Multi-app: Dockerfile.{appName}
	if plan.Apps[0].DockerfilePath != "/workspace/Dockerfile.api" {
		t.Errorf("expected multi-app dockerfile name, got %q", plan.Apps[0].DockerfilePath)
	}
	if plan.Apps[1].DockerfilePath != "/workspace/Dockerfile.worker" {
		t.Errorf("expected multi-app dockerfile name, got %q", plan.Apps[1].DockerfilePath)
	}
}

func TestCreateBuildPlan_PlatformBuildArgsAreAlwaysPresent(t *testing.T) {
	// B-094: this test covered the invalid-key filter over `AppUnit.Env`. The field and the
	// filter left with the dead copy of the reserved-env rule — no production site populated
	// the field, so the loop never iterated. What survives, and is still real, is the
	// guarantee that the platform-injected build args reach the plan.
	units := []AppUnit{
		{Name: "api", Type: "server", Port: 3000, Path: ".", Runtime: "node", Build: "buildpack"},
	}

	plan := mustPlan(t, units)

	if plan.Apps[0].BuildArgs["COMMIT_SHA"] != "sha123" {
		t.Errorf("COMMIT_SHA = %q, want sha123", plan.Apps[0].BuildArgs["COMMIT_SHA"])
	}
	if plan.Apps[0].BuildArgs["APP_NAME"] != "api" {
		t.Errorf("APP_NAME = %q, want api", plan.Apps[0].BuildArgs["APP_NAME"])
	}
}

// testRegistry is the tenant registry the plans of these tests push to.
var testRegistry = naming.TenantRegistry{Host: "registry.example.com", Prefix: "loop-runtime-tenants"}

func mustPlan(t *testing.T, units []AppUnit) BuildPlan {
	t.Helper()
	plan, err := CreateBuildPlan(units, testRegistry, "tn-1", "proj-0a1b2c3d", "sha123", "build-0123456789abcdef")
	if err != nil {
		t.Fatalf("CreateBuildPlan: %v", err)
	}
	return plan
}

// Every app of a build pushes to, and caches in, its own repository under the project's id:
// the repository the API creates before the push.
func TestCreateBuildPlanNamesEachAppsRepositoryUnderTheProjectID(t *testing.T) {
	plan := mustPlan(t, []AppUnit{{Name: "api", Type: "server", Port: 3000, Path: ".", Runtime: "node", Build: "buildpack"}})
	app := plan.Apps[0]
	if want := "loop-runtime-tenants/tn-1/proj-0a1b2c3d/api"; app.Repository != want {
		t.Errorf("Repository = %q, want %q", app.Repository, want)
	}
	if want := "registry.example.com/loop-runtime-tenants/tn-1/proj-0a1b2c3d/api:sha123-build-0123456789abcdef"; app.ImageTag != want {
		t.Errorf("ImageTag = %q, want %q", app.ImageTag, want)
	}
	if want := "registry.example.com/loop-runtime-tenants/tn-1/proj-0a1b2c3d/api:buildcache"; app.CacheRef != want {
		t.Errorf("CacheRef = %q, want %q", app.CacheRef, want)
	}
}

func TestCreateBuildPlanRefusesABuildWithoutAProjectID(t *testing.T) {
	units := []AppUnit{{Name: "api", Type: "server", Port: 3000, Path: ".", Runtime: "node", Build: "buildpack"}}
	if plan, err := CreateBuildPlan(units, testRegistry, "tn-1", "", "sha123", "build-0123456789abcdef"); err == nil {
		t.Fatalf("a build of no project planned %+v", plan)
	}
}
