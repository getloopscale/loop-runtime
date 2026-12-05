// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/deploy.sh against the company forge.
//
// GitHub stays the official home of the repository. When it cannot serve the deploy (no
// anonymous read, no Actions), the staging host points the same script at the forge with
// the DEPLOY_* variables. Two things differ there, and each has a test below: the run list
// carries no `name`, and the registry issues no anonymous token. The nodes reach the
// images of the forge through infra/staging/registry-mirror.sh, under the same names.

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// forgeArtifactsRun is the commit's artifacts run as Gitea lists it: `name` is null and
// the workflow file comes in `path`, followed by the ref.
func (h *deployHarness) forgeArtifactsRun(status, conclusion string) {
	h.github.mu.Lock()
	defer h.github.mu.Unlock()
	h.github.runs = []map[string]any{
		{"id": 3, "run_attempt": 1, "name": nil, "path": "ci.yml@refs/heads/develop", "status": "completed", "conclusion": "failure", "created_at": time.Now().UTC().Format(time.RFC3339)},
		{"id": 7, "run_attempt": 1, "name": nil, "path": "release-artifacts.yml@refs/heads/develop", "status": status, "conclusion": conclusion, "created_at": time.Now().UTC().Format(time.RFC3339)},
	}
}

func TestStagingDeployFindsTheArtifactsRunByItsWorkflowFile(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.forgeArtifactsRun("completed", "success")
	h.github.published["loop-runtime-api:develop-"+sha[:7]] = true

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	calls := h.deployedTags()
	if len(calls) != 1 {
		t.Fatalf("the platform ran %d times, want 1: a run listed by `path` alone is the artifacts run\n%s", len(calls), out)
	}
	if got, want := calls[0]["loop-runtime-api"], "develop-"+sha[:7]; got != want {
		t.Errorf("loop-runtime-api deployed as %q, want %q", got, want)
	}
}

// The path GitHub reports is the full one under .github/workflows; it selects the same run.
func TestStagingDeployFindsTheArtifactsRunByTheFullPathGitHubReports(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.github.mu.Lock()
	h.github.runs = []map[string]any{{"id": 7, "run_attempt": 1, "name": "renamed", "path": ".github/workflows/release-artifacts.yml", "status": "in_progress", "conclusion": nil, "created_at": time.Now().UTC().Format(time.RFC3339)}}
	h.github.mu.Unlock()

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "artifacts run 7 is in_progress; waiting") {
		t.Errorf("the deploy did not wait for the run it should have found by path:\n%s", out)
	}
}

func TestStagingDeployLogsInToARegistryThatIssuesNoAnonymousToken(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.github.published["loop-runtime-api:develop-"+sha[:7]] = true
	h.github.registryLogin = "deploy:registry-secret"
	auth := filepath.Join(t.TempDir(), "registry-auth")
	if err := os.WriteFile(auth, []byte("deploy:registry-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = []string{
		"DEPLOY_REGISTRY_TOKEN_URL=" + h.server.URL + "/v2/token",
		"DEPLOY_REGISTRY_SERVICE=container_registry",
		"DEPLOY_REGISTRY_AUTH_FILE=" + auth,
	}

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	calls := h.deployedTags()
	if len(calls) != 1 {
		t.Fatalf("the platform ran %d times, want 1\n%s", len(calls), out)
	}
	if got, want := calls[0]["loop-runtime-api"], "develop-"+sha[:7]; got != want {
		t.Errorf("loop-runtime-api deployed as %q, want %q: the image is published, but only a logged-in request can see it", got, want)
	}
	if strings.Contains(out, "registry-secret") {
		t.Errorf("the registry password reached the output:\n%s", out)
	}
}
