// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The admission contract of cell delivery runs against a real API server in ci.yml's
// operator-admission job, and `CI gate`, the one required check, requires it green on
// every event: it needs no secret, so a fork runs it too.

func TestCIGateRequiresTheOperatorAdmissionJob(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"green", map[string]string{"OPERATOR_ADMISSION": "success"}, false},
		{"green on a fork", map[string]string{"OPERATOR_ADMISSION": "success", "IS_FORK": "true", "GO": "skipped", "TENANT": "skipped"}, false},
		{"red", map[string]string{"OPERATOR_ADMISSION": "failure"}, true},
		{"cancelled", map[string]string{"OPERATOR_ADMISSION": "cancelled"}, true},
		{"skipped", map[string]string{"OPERATOR_ADMISSION": "skipped"}, true},
		{"skipped on a fork", map[string]string{"OPERATOR_ADMISSION": "skipped", "IS_FORK": "true", "GO": "skipped", "TENANT": "skipped"}, true},
		{"no result", map[string]string{"OPERATOR_ADMISSION": ""}, true},
		{"a push to develop, red", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "PREPROD_PINS": "skipped", "OPERATOR_ADMISSION": "failure"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
			for k, v := range c.env {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestOperatorAdmissionJobRunsTheEnvtestSuite(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			Needs           any               `yaml:"needs"`
			If              string            `yaml:"if"`
			TimeoutMinutes  int               `yaml:"timeout-minutes"`
			Permissions     map[string]string `yaml:"permissions"`
			Env             map[string]string `yaml:"env"`
			ContinueOnError any               `yaml:"continue-on-error"`
			Steps           []ciStep          `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["operator-admission"]
	if !ok {
		t.Fatal("ci.yml has no operator-admission job")
	}
	if job.If != "" || job.Needs != nil {
		t.Errorf("operator-admission must run on every event, unconditionally: if %q, needs %v", job.If, job.Needs)
	}
	if job.ContinueOnError != nil {
		t.Errorf("operator-admission may not continue on error: %v", job.ContinueOnError)
	}
	if job.TimeoutMinutes <= 0 || job.TimeoutMinutes > 30 {
		t.Errorf("timeout-minutes = %d, want 1 to 30", job.TimeoutMinutes)
	}
	if len(job.Permissions) != 1 || job.Permissions["contents"] != "read" {
		t.Errorf("permissions = %v, want only contents: read", job.Permissions)
	}
	if !regexp.MustCompile(`^1\.34\.\d+$`).MatchString(job.Env["ENVTEST_K8S_VERSION"]) {
		t.Errorf("ENVTEST_K8S_VERSION = %q, want the 1.34 line the cells run", job.Env["ENVTEST_K8S_VERSION"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(job.Env["SETUP_ENVTEST_REF"]) {
		t.Errorf("SETUP_ENVTEST_REF = %q, want a commit SHA", job.Env["SETUP_ENVTEST_REF"])
	}
	var installs, runs bool
	for _, step := range job.Steps {
		if step.Uses != "" && !strings.HasPrefix(step.Uses, "./") && !regexp.MustCompile(`@[0-9a-f]{40}( |$)`).MatchString(step.Uses) {
			t.Errorf("step %q uses %q, not pinned to a commit SHA", step.Name, step.Uses)
		}
		installs = installs || strings.Contains(step.Run, "sigs.k8s.io/controller-runtime/tools/setup-envtest@${SETUP_ENVTEST_REF}") &&
			strings.Contains(step.Run, `use "${ENVTEST_K8S_VERSION}"`) && strings.Contains(step.Run, "KUBEBUILDER_ASSETS=")
		runs = runs || regexp.MustCompile(`go test .*\./internal/deliveryadmission/`).MatchString(step.Run)
	}
	if !installs {
		t.Error("no step installs setup-envtest at SETUP_ENVTEST_REF and exports KUBEBUILDER_ASSETS for ENVTEST_K8S_VERSION")
	}
	if !runs {
		t.Error("no step runs the tests of operators/internal/deliveryadmission")
	}
	gate := ciJobs(t, "ci.yml")["ci-gate"]
	if !regexp.MustCompile(`\boperator-admission\b`).MatchString(strings.Join(toStrings(gate.Needs), " ")) {
		t.Errorf("CI gate does not need operator-admission: %v", gate.Needs)
	}
}
