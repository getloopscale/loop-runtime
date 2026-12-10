// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The image build reads the private Go modules with a token. A caller can hand the reusable a
// GitHub App private key instead of a long-lived personal access token; the reusable then mints
// a short-lived installation token, read-only on contents, and gives it to the build as the same
// `gomod_token` BuildKit secret the Dockerfiles already read. GOMOD_TOKEN and GOMOD_SSH_KEY keep
// working for the callers that still pass them (loop-console#809).

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const modulesTokenStepID = "modules-token"

var pinnedAppTokenAction = regexp.MustCompile(`^actions/create-github-app-token@[0-9a-f]{40}$`)

type buildPublishContract struct {
	On struct {
		WorkflowCall struct {
			Inputs  map[string]map[string]any `yaml:"inputs"`
			Secrets map[string]map[string]any `yaml:"secrets"`
		} `yaml:"workflow_call"`
	} `yaml:"on"`
	Jobs map[string]struct {
		Env   map[string]string `yaml:"env"`
		Steps []workflowStep    `yaml:"steps"`
	} `yaml:"jobs"`
}

func loadBuildPublishContract(t *testing.T) buildPublishContract {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), buildPublishWorkflow))
	if err != nil {
		t.Fatalf("%s: %v", buildPublishWorkflow, err)
	}
	var wf buildPublishContract
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("%s is not valid YAML: %v", buildPublishWorkflow, err)
	}
	return wf
}

// The key and the client id are optional, so the callers that pass nothing new still load.
func TestBuildPublishAcceptsAnOptionalModulesAppKey(t *testing.T) {
	wf := loadBuildPublishContract(t)
	call := wf.On.WorkflowCall
	for _, name := range []string{"CI_MODULES_APP_PRIVATE_KEY", "GOMOD_TOKEN", "GOMOD_SSH_KEY"} {
		secret, ok := call.Secrets[name]
		if !ok {
			t.Errorf("workflow_call.secrets does not declare %s", name)
			continue
		}
		if required, _ := secret["required"].(bool); required {
			t.Errorf("workflow_call.secrets.%s is required; existing callers do not pass it", name)
		}
	}
	for _, name := range []string{"modules_app_client_id", "modules_app_repositories"} {
		input, ok := call.Inputs[name]
		if !ok {
			t.Errorf("workflow_call.inputs does not declare %s", name)
			continue
		}
		if required, _ := input["required"].(bool); required {
			t.Errorf("workflow_call.inputs.%s is required; existing callers do not pass it", name)
		}
	}
}

// The token is minted by a pinned action, read-only, before the first build that needs it, and
// only when the caller passed a key.
func TestBuildPublishMintsTheModulesTokenBeforeTheBuilds(t *testing.T) {
	wf := loadBuildPublishContract(t)
	job, ok := wf.Jobs["build-publish"]
	if !ok {
		t.Fatal("job build-publish not found")
	}
	if got := job.Env["MODULES_APP_KEY_SET"]; got != "${{ secrets.CI_MODULES_APP_PRIVATE_KEY != '' }}" {
		t.Errorf("job env MODULES_APP_KEY_SET = %q; the mint step cannot read secrets in its `if:`", got)
	}
	mintAt, firstBuildAt := -1, -1
	for i, step := range job.Steps {
		if step.ID == modulesTokenStepID {
			mintAt = i
			if !pinnedAppTokenAction.MatchString(step.Uses) {
				t.Errorf("step %q uses %q, want actions/create-github-app-token pinned to a 40-character SHA", step.Name, step.Uses)
			}
			if !strings.Contains(step.If, "env.MODULES_APP_KEY_SET == 'true'") {
				t.Errorf("step %q runs without a key: if = %q", step.Name, step.If)
			}
			for key, want := range map[string]string{
				"client-id":           "${{ inputs.modules_app_client_id }}",
				"private-key":         "${{ secrets.CI_MODULES_APP_PRIVATE_KEY }}",
				"owner":               "${{ github.repository_owner }}",
				"repositories":        "${{ inputs.modules_app_repositories }}",
				"permission-contents": "read",
			} {
				if got := step.With[key]; got != want {
					t.Errorf("step %q: with.%s = %q, want %q", step.Name, key, got, want)
				}
			}
		}
		if strings.HasPrefix(step.Uses, "docker/build-push-action@") && firstBuildAt < 0 {
			firstBuildAt = i
		}
	}
	if mintAt < 0 {
		t.Fatalf("no step with id %q mints the modules token", modulesTokenStepID)
	}
	if firstBuildAt >= 0 && mintAt > firstBuildAt {
		t.Errorf("the modules token is minted at step %d, after the first build at step %d", mintAt, firstBuildAt)
	}
}

// Every build hands the minted token to the Dockerfile, with GOMOD_TOKEN as the fallback and
// the forge token still first when FORGE_HOST is set.
func TestBuildPublishBuildsReadModulesWithTheMintedToken(t *testing.T) {
	wf := loadBuildPublishContract(t)
	const want = "gomod_token=${{ vars.FORGE_HOST != '' && secrets.FORGE_TOKEN || steps.modules-token.outputs.token || secrets.GOMOD_TOKEN }}"
	builds := 0
	for _, step := range wf.Jobs["build-publish"].Steps {
		if !strings.HasPrefix(step.Uses, "docker/build-push-action@") {
			continue
		}
		builds++
		if got := strings.TrimSpace(step.With["secrets"]); got != want {
			t.Errorf("step %q: secrets = %q, want %q", step.Name, got, want)
		}
	}
	if builds < 2 {
		t.Fatalf("found %d docker/build-push-action steps, expected the scan build and the push build", builds)
	}
}
