// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Build once, publish after the caller's gates: `candidate_tag` builds and pushes one tag only,
// and `promote_from` copies that digest to the channel tags without building again. With
// neither input the workflow behaves as before for every other caller.

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type candidateStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

type candidateJob struct {
	If    string          `yaml:"if"`
	Steps []candidateStep `yaml:"steps"`
}

func loadBuildPublishJobs(t *testing.T) (build, promote candidateJob) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), buildPublishWorkflow))
	if err != nil {
		t.Fatalf("%s: %v", buildPublishWorkflow, err)
	}
	var wf struct {
		Jobs map[string]candidateJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("%s is not valid YAML: %v", buildPublishWorkflow, err)
	}
	var ok bool
	if build, ok = wf.Jobs["build-publish"]; !ok {
		t.Fatalf("%s has no build-publish job", buildPublishWorkflow)
	}
	if promote, ok = wf.Jobs["promote"]; !ok {
		t.Fatalf("%s has no promote job", buildPublishWorkflow)
	}
	return build, promote
}

func stepNamed(t *testing.T, job candidateJob, name string) (int, candidateStep) {
	t.Helper()
	for i, step := range job.Steps {
		if step.Name == name || step.ID == name {
			return i, step
		}
	}
	t.Fatalf("no step %q", name)
	return -1, candidateStep{}
}

func TestBuildPublishCandidateInputsAreOptional(t *testing.T) {
	inputs := loadBuildPublishContract(t).On.WorkflowCall.Inputs
	for _, name := range []string{"candidate_tag", "promote_from"} {
		input, ok := inputs[name]
		if !ok {
			t.Errorf("workflow_call.inputs does not declare %s", name)
			continue
		}
		if required, _ := input["required"].(bool); required {
			t.Errorf("%s is required; the callers that do not pass it would stop loading", name)
		}
		if def, _ := input["default"].(string); def != "" {
			t.Errorf("%s defaults to %q; empty must keep the single build-and-publish run", name, def)
		}
	}
}

// Exactly one of the two jobs runs for a call.
func TestBuildPublishRunsEitherTheBuildOrThePromotion(t *testing.T) {
	build, promote := loadBuildPublishJobs(t)
	if !strings.Contains(build.If, "inputs.promote_from == ''") {
		t.Errorf("build-publish.if = %q; a promotion call would build and push again", build.If)
	}
	if !strings.Contains(promote.If, "inputs.promote_from != ''") {
		t.Errorf("promote.if = %q; it would run on every plain build", promote.If)
	}
}

// With a candidate tag the push names that tag and nothing a consumer pulls.
func TestBuildPublishPushesOnlyTheCandidateTagWhenOneIsGiven(t *testing.T) {
	build, _ := loadBuildPublishJobs(t)
	_, push := stepNamed(t, build, "build")
	lines := 0
	for _, line := range strings.Split(push.With["tags"], "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines++
		switch {
		case strings.Contains(line, "inputs.candidate_tag != ''") && strings.Contains(line, "inputs.candidate_tag)"):
		case strings.Contains(line, "inputs.candidate_tag == ''"):
		default:
			t.Errorf("push tag line %q is not switched by candidate_tag; it would leave before the caller's gates", line)
		}
	}
	if lines == 0 {
		t.Fatal("the push step declares no tags")
	}
}

// Both jobs refuse ECR and Docker Hub with these inputs, before any registry login.
func TestBuildPublishRefusesCandidateModesWithAnotherRegistry(t *testing.T) {
	build, promote := loadBuildPublishJobs(t)
	for name, job := range map[string]candidateJob{"build-publish": build, "promote": promote} {
		check, step := stepNamed(t, job, "Check the candidate and promotion inputs")
		for _, input := range []string{"inputs.ecr_registry", "inputs.dockerhub_image"} {
			found := false
			for _, v := range step.Env {
				if strings.Contains(v, input) {
					found = true
				}
			}
			if !found || !strings.Contains(step.Run, "exit 1") {
				t.Errorf("%s: the check does not refuse %s", name, input)
			}
		}
		login, _ := stepNamed(t, job, "Login to the image registry")
		if check > login {
			t.Errorf("%s: the check runs after the registry login", name)
		}
	}
}

// The promotion computes the same channel tags and the same registry as the build would.
func TestBuildPublishPromotionUsesTheBuildTagRules(t *testing.T) {
	build, promote := loadBuildPublishJobs(t)
	for _, name := range []string{"meta", "resolve-registry", "Check the candidate and promotion inputs", "Login to the image registry"} {
		_, b := stepNamed(t, build, name)
		_, p := stepNamed(t, promote, name)
		if b.Run != p.Run || b.Uses != p.Uses || !mapsEqual(b.With, p.With) || !mapsEqual(b.Env, p.Env) {
			t.Errorf("step %q differs between build-publish and promote; the promotion would tag "+
				"or resolve differently from a plain publish", name)
		}
	}
}

// The promotion copies by digest, checks every tag, and verifies the signature on that digest.
func TestBuildPublishPromotionCopiesTheDigestAndVerifiesIt(t *testing.T) {
	build, promote := loadBuildPublishJobs(t)
	copyAt, copyStep := stepNamed(t, promote, "promote")
	for _, want := range []string{"imagetools create", "@${digest}", "!= \"$digest\""} {
		if !strings.Contains(copyStep.Run, want) {
			t.Errorf("the promote step does not contain %q", want)
		}
	}
	verifyAt, verify := stepNamed(t, promote, "Verify the signature (identity-pinned)")
	_, buildVerify := stepNamed(t, build, "Verify the signature (identity-pinned)")
	if verifyAt < copyAt {
		t.Error("the signature is verified before the copy")
	}
	if verify.Run != buildVerify.Run {
		t.Error("the promotion verifies with another identity than the build")
	}
	if !strings.Contains(verify.Env["IMAGE_REF"], "steps.promote.outputs.digest") {
		t.Errorf("the promotion verifies %q, not the promoted digest", verify.Env["IMAGE_REF"])
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
