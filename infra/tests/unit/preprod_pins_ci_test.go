// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The check that preprod's pins exist and are the newest builds lives in ci.yml, so `CI gate`,
// the one required check, requires it on a pull request that changes the pins and on nothing else.

type ciJob struct {
	Name  string `yaml:"name"`
	Needs any    `yaml:"needs"`
	If    string `yaml:"if"`
	// Environment is a name or a map with one.
	Environment     any               `yaml:"environment"`
	Uses            string            `yaml:"uses"`
	With            map[string]any    `yaml:"with"`
	Outputs         map[string]string `yaml:"outputs"`
	Steps           []ciStep          `yaml:"steps"`
	Secrets         any               `yaml:"secrets"`
	ContinueOnError any               `yaml:"continue-on-error"`
}

type ciStep struct {
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]any    `yaml:"with"`
}

func ciJobs(t *testing.T, workflow string) map[string]ciJob {
	t.Helper()
	var wf struct {
		Jobs map[string]ciJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", workflow)), &wf); err != nil {
		t.Fatalf("%s: %v", workflow, err)
	}
	return wf.Jobs
}

// runCIGate runs the script of ci.yml's `CI gate` with every other job green and the given
// environment on top.
func runCIGate(t *testing.T, env map[string]string) (string, error) {
	t.Helper()
	gate, ok := ciJobs(t, "ci.yml")["ci-gate"]
	if !ok || len(gate.Steps) == 0 {
		t.Fatal("ci.yml has no ci-gate job with a step")
	}
	step := gate.Steps[0]
	vars := map[string]string{"FULL_TIER": "false", "IS_FORK": "false", "IS_PR": "true", "CHANGES": "success",
		"ENVTEST_CACHE": "success", "GO": "success", "RACE": "skipped", "TENANT": "success", "PUBLIC": "success",
		"K6_SCRIPTS": "success", "FORMAL": "skipped", "FORMAL_CHANGED": "false",
		"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_ADMISSION": "passed", "OPERATOR_ADMISSION_DELIVERYADMISSION_0": "passed",
		"OPERATOR_ADMISSION_DELIVERYADMISSION_1": "passed", "OPERATOR_ADMISSION_DELIVERYADMISSION_2": "passed", "OPERATOR_ADMISSION_BARRIER_0": "passed",
		"OPERATOR_ADMISSION_BARRIER_1": "passed", "OPERATOR_ADMISSION_BARRIER_2": "passed", "OPERATOR_ADMISSION_BARRIER_3": "passed", "OPERATOR_ADMISSION_WORKLOADS": "passed",
		"OPERATOR_ADMISSION_WORKLOADS_APPLY": "passed", "OPERATOR_ADMISSION_RELEASEAPPLY_0": "passed",
		"OPERATOR_ADMISSION_RELEASEAPPLY_1": "passed", "OPERATOR_ADMISSION_RELEASEAPPLY_2": "passed", "OPERATOR_ADMISSION_RELEASEAPPLY_3": "passed", "OPERATOR_ADMISSION_CONTROLLERS_UNITS": "passed",
		"OPERATOR_ADMISSION_CONTROLLERS_TENANT": "passed", "OPERATOR_ADMISSION_CONTROLLERS_ROUTES": "passed", "MATRIX_ISSUES": "success"}
	vars["CLONE_RUNNER"], vars["SOURCE_IMAGES"] = "skipped", "skipped"
	vars["OPERATOR_KIND_CHANGED"], vars["OPERATOR_KIND"] = "false", "skipped"
	vars["EMULATOR_PINS_CHANGED"], vars["EMULATOR_PINS"] = "false", "skipped"
	// The changelog check runs on a pull request into develop and nowhere else.
	vars["CHANGELOG_FRAGMENTS_REQUIRED"], vars["CHANGELOG_FRAGMENTS"] = "true", "success"
	// prior-verdict runs on a push and a merge group only; on a pull request it is skipped and
	// reports nothing.
	vars["PRIOR_VERDICT"] = "skipped"
	if env["IS_PR"] == "false" {
		vars["EVENT"], vars["PRIOR_VERDICT"] = "push", "success"
		vars["TREE_REUSED"], vars["FORMAL_REUSED"] = "run", "run"
		vars["CHANGELOG_FRAGMENTS_REQUIRED"], vars["CHANGELOG_FRAGMENTS"] = "false", "skipped"
		vars["CLONE_RUNNER"] = "success"
		vars["SOURCE_IMAGES"] = "success"
		vars["OPERATOR_KIND"] = "success"
	}
	// The jobs of the full tier only are skipped on a pull request into develop, where the
	// operators job tests the affected packages instead of operator-admission.
	if env["FULL_TIER"] == "true" {
		vars["RACE"], vars["OPERATORS"] = "success", "skipped"
		vars["CLONE_RUNNER"], vars["SOURCE_IMAGES"] = "success", "success"
	} else {
		vars["TENANT"], vars["OPERATOR_ADMISSION"], vars["MATRIX_ISSUES"] = "skipped", "skipped", "skipped"
		vars["CLONE_RUNNER"], vars["SOURCE_IMAGES"], vars["OPERATORS"] = "skipped", "skipped", "success"
	}
	for k, v := range env {
		vars[k] = v
	}
	for name := range step.Env {
		if _, ok := vars[name]; !ok {
			vars[name] = ""
		}
	}
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCIGateRequiresThePinCheckOnlyWhenAPullRequestChangesThePins(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"pins changed, check green", map[string]string{"PINS_CHANGED": "true", "PREPROD_PINS": "success"}, false},
		{"pins changed, check red", map[string]string{"PINS_CHANGED": "true", "PREPROD_PINS": "failure"}, true},
		{"pins changed, check skipped", map[string]string{"PINS_CHANGED": "true", "PREPROD_PINS": "skipped"}, true},
		{"pins unchanged, check skipped", map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}, false},
		{"a push to develop, check skipped", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "PINS_CHANGED": "", "PREPROD_PINS": "skipped", "FORMAL": "success", "FORMAL_CHANGED": ""}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runCIGate(t, c.env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsThePinCheckWhenAPullRequestChangesThePins(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	changes := jobs["changes"]
	if changes.Outputs["preprod_pins"] == "" {
		t.Fatal("the changes job has no preprod_pins output")
	}
	var filters string
	for _, step := range changes.Steps {
		if f, ok := step.With["filters"].(string); ok {
			filters = f
		}
	}
	var parsed map[string][]string
	if err := yaml.Unmarshal([]byte(filters), &parsed); err != nil {
		t.Fatalf("the changes filters are not YAML: %v", err)
	}
	for _, path := range []string{"infra/helmfile/environments/preprod.yaml", "infra/preprod/images.sh"} {
		found := false
		for _, p := range parsed["preprod_pins"] {
			found = found || p == path
		}
		if !found {
			t.Errorf("the preprod_pins filter does not list %s: %v", path, parsed["preprod_pins"])
		}
	}
	pins, ok := jobs["preprod-pins"]
	if !ok {
		t.Fatal("ci.yml has no preprod-pins job")
	}
	if pins.Uses != "./.github/workflows/preprod-images.yml" || !strings.Contains(pins.If, "needs.changes.outputs.preprod_pins == 'true'") {
		t.Errorf("preprod-pins must call preprod-images.yml when the pins changed; uses %q, if %q", pins.Uses, pins.If)
	}
	if !regexp.MustCompile(`\bpreprod-pins\b`).MatchString(strings.Join(toStrings(jobs["ci-gate"].Needs), " ")) {
		t.Errorf("CI gate does not need preprod-pins: %v", jobs["ci-gate"].Needs)
	}
}

// After develop publishes images, the pins move by pull request, with the GitHub App's token.
// The job may not fail the publish: staging deploys only after a green artifacts run.
func TestDevelopPublishesOpenThePinsPullRequestWithTheAppToken(t *testing.T) {
	job, ok := ciJobs(t, "release-artifacts.yml")["preprod-pins"]
	if !ok {
		t.Fatal("release-artifacts.yml has no preprod-pins job")
	}
	if !strings.Contains(job.If, "refs/heads/develop") || !strings.Contains(job.If, "needs.images.result == 'success'") {
		t.Errorf("preprod-pins must run on develop after the images were published: if %q", job.If)
	}
	if job.ContinueOnError != true {
		t.Errorf("preprod-pins must not fail the publish: continue-on-error is %v", job.ContinueOnError)
	}
	var token, script bool
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "actions/create-github-app-token@") {
			token = true
		}
		if strings.Contains(step.Run, "infra/preprod/pins-pr.sh") {
			script = true
			if !strings.Contains(step.Env["GH_TOKEN"], "steps.") {
				t.Errorf("pins-pr.sh must run with the App's token, not %q", step.Env["GH_TOKEN"])
			}
		}
	}
	if !token || !script {
		t.Errorf("preprod-pins must mint the App token (%v) and run pins-pr.sh (%v)", token, script)
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "release-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pat := range []string{"secrets.GH_PAT", "secrets.PAT", "PERSONAL_ACCESS_TOKEN"} {
		if strings.Contains(string(b), pat) {
			t.Errorf("release-artifacts.yml uses a personal token: %s", pat)
		}
	}
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// The clone runner image is built and run in CI (source-unpack --self-check as UID 1000)
// on the full tier (the merge queue, a push, a pull request into main) and never on a pull
// request into develop; the gate refuses a result that is not that.
func TestCIGateRequiresTheCloneRunnerImageJobWhereTheImageChanged(t *testing.T) {
	for _, c := range []struct {
		name    string
		env     map[string]string
		failure bool
	}{
		{"pull request into develop, skipped", map[string]string{"CLONE_RUNNER": "skipped"}, false},
		{"pull request into develop, ran anyway", map[string]string{"CLONE_RUNNER": "success"}, true},
		{"merge group, skipped", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success", "CLONE_RUNNER": "skipped"}, true},
		{"merge group, red", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success", "CLONE_RUNNER": "failure"}, true},
		{"merge group, green", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success", "CLONE_RUNNER": "success"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
			for k, v := range c.env {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.failure {
				t.Fatalf("err = %v, want failure %v:\n%s", err, c.failure, out)
			}
		})
	}
}

// The final images of the API, the controller and the tenant operator are built and
// run in CI on the full tier and never on a pull request into develop; a fork pull
// request into main, which receives no secret for the private module, may skip them.
func TestCIGateRequiresTheSourceImagesJobWhereTheirCodeChanged(t *testing.T) {
	push := map[string]string{"IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success"}
	for _, c := range []struct {
		name    string
		base    map[string]string
		env     map[string]string
		failure bool
	}{
		{"pull request into develop, skipped", nil, map[string]string{"SOURCE_IMAGES": "skipped"}, false},
		{"pull request into develop, ran anyway", nil, map[string]string{"SOURCE_IMAGES": "success"}, true},
		{"push, skipped", push, map[string]string{"SOURCE_IMAGES": "skipped"}, true},
		{"push, red", push, map[string]string{"SOURCE_IMAGES": "failure"}, true},
		{"push, green", push, map[string]string{"SOURCE_IMAGES": "success"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
			for k, v := range c.base {
				env[k] = v
			}
			for k, v := range c.env {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.failure {
				t.Fatalf("err = %v, want failure %v:\n%s", err, c.failure, out)
			}
		})
	}
}

// The job runs both binaries of the API image with the source self-check, as the
// API pod runs (UID 1000, read-only root, writable /tmp), and starts the tenant
// operator image.
func TestCIRunsTheSourcePathInTheFinalAPIImage(t *testing.T) {
	job, ok := ciJobs(t, "ci.yml")["source-images"]
	if !ok {
		t.Fatal("ci.yml has no source-images job")
	}
	var script strings.Builder
	for _, step := range job.Steps {
		script.WriteString(step.Run)
	}
	for _, want := range []string{
		"-f api/Dockerfile", "/loop-runtime-api /loop-runtime-controller", "--user 1000", "--read-only", "--tmpfs /tmp",
		"--source-self-check", "-f operators/Dockerfile.tenant-operator", "loop-runtime-tenant-operator:ci --help",
	} {
		if !strings.Contains(script.String(), want) {
			t.Errorf("the source-images job does not run %q:\n%s", want, script.String())
		}
	}
}
