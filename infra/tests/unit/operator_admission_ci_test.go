// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"slices"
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
		{"green with a shard that never ran", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_WORKLOADS": ""}, true},
		{"green with the admission shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_ADMISSION": ""}, true},
		{"green with the workloads-apply shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_WORKLOADS_APPLY": ""}, true},
		{"green with a shard of the barrier mutants silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_BARRIER_1": ""}, true},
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
			Outputs         map[string]string `yaml:"outputs"`
			Strategy        struct {
				FailFast *bool `yaml:"fail-fast"`
				Matrix   struct {
					Include []map[string]string `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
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
		runs = runs || slices.Equal(executedLines(step.Run), []string{"set -euo pipefail", `read -ra packages <<<"${PACKAGES}"`, `go test -count=1 -v ${RUN:+-run "${RUN}"} "${packages[@]}"`}) &&
			step.Env["PACKAGES"] == "${{ matrix.packages }}" && step.Env["RUN"] == "${{ matrix.run }}" && step.Env["MUTATIONTEST_SHARD"] == "${{ matrix.mutants }}"
	}
	// The last step reports the shard in an output named after it, which CI gate requires.
	if last := job.Steps[len(job.Steps)-1]; last.ID != "passed" || last.Env["SHARD"] != "${{ matrix.shard }}" ||
		!slices.Equal(executedLines(last.Run), []string{`echo "${SHARD}=passed" >>"${GITHUB_OUTPUT}"`}) {
		t.Errorf("the last step of operator-admission is %+v, want the step passed reporting its shard", last)
	}
	// The shards together run every package of the suite, and one red shard fails the job.
	if job.Strategy.FailFast == nil || *job.Strategy.FailFast {
		t.Error("operator-admission must set fail-fast: false, so every shard reports")
	}
	// A package runs in one shard, or in several that each run a share of its mutants
	// (operators/internal/mutationtest/ci_shards_test.go checks the shares cover them all).
	shards := map[string]bool{}
	split := map[string]bool{}
	for _, shard := range job.Strategy.Matrix.Include {
		if strings.ContainsAny(shard["packages"], "\n\r") {
			t.Errorf("shard %s lists its packages on more than one line, and read -ra reads only the first", shard["shard"])
		}
		if job.Outputs[shard["shard"]] != "${{ steps.passed.outputs."+shard["shard"]+" }}" {
			t.Errorf("shard %s has no output of its own: outputs %v", shard["shard"], job.Outputs)
		}
		for _, pkg := range strings.Fields(shard["packages"]) {
			if shards[pkg] && (shard["mutants"] == "" || !split[pkg]) {
				t.Errorf("package %s runs in two shards, and not each with a share of its mutants", pkg)
			}
			if !shards[pkg] || split[pkg] {
				split[pkg] = shard["mutants"] != ""
			}
			shards[pkg] = true
		}
	}
	for _, pkg := range []string{"./internal/deliveryadmission/", "./internal/celldelivery/", "./internal/barrier/", "./internal/roots/",
		"./internal/exclusion/", "./internal/deliveryagent/", "./internal/scalebounds/", "./internal/health/", "./internal/releaseapply/", "./internal/envtestguard/...", "./internal/mutationtest/"} {
		if !shards[pkg] {
			t.Errorf("no shard of operator-admission runs %s", pkg)
		}
	}
	if !installs {
		t.Error("no step installs setup-envtest at SETUP_ENVTEST_REF and exports KUBEBUILDER_ASSETS for ENVTEST_K8S_VERSION")
	}
	if !runs {
		t.Error("no step runs the tests of operators/internal/deliveryadmission, operators/internal/celldelivery, operators/internal/barrier, operators/internal/roots, operators/internal/exclusion and operators/internal/deliveryagent")
	}
	gate := ciJobs(t, "ci.yml")["ci-gate"]
	if !regexp.MustCompile(`\boperator-admission\b`).MatchString(strings.Join(toStrings(gate.Needs), " ")) {
		t.Errorf("CI gate does not need operator-admission: %v", gate.Needs)
	}
}

// The gate reads the operator-admission job's own result. runCIGate feeds the
// gate's script an environment the test chooses, so this ties that variable to
// the job in the workflow.
func TestCIGateReadsTheOperatorAdmissionResult(t *testing.T) {
	const want = "${{ needs.operator-admission.result }}"
	var found []string
	for _, step := range ciJobs(t, "ci.yml")["ci-gate"].Steps {
		if v, ok := step.Env["OPERATOR_ADMISSION"]; ok {
			found = append(found, v)
		}
	}
	if len(found) != 1 || found[0] != want {
		t.Errorf("ci-gate steps set OPERATOR_ADMISSION to %q, want exactly one step setting it to %q", found, want)
	}
}

// setup-envtest picks its binaries from an index. Its default is the index at
// controller-tools HEAD, which moves; the job pins it to one commit, whose index
// also fixes the SHA-512 setup-envtest checks the archive against.
func TestOperatorAdmissionJobPinsTheEnvtestIndex(t *testing.T) {
	job := ciJobs(t, "ci.yml")["operator-admission"]
	var wf struct {
		Jobs map[string]struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	index := wf.Jobs["operator-admission"].Env["ENVTEST_INDEX"]
	pinned := regexp.MustCompile(`^https://raw\.githubusercontent\.com/kubernetes-sigs/controller-tools/[0-9a-f]{40}/envtest-releases\.yaml$`)
	if !pinned.MatchString(index) {
		t.Errorf("ENVTEST_INDEX = %q, want the controller-tools envtest index at a commit SHA", index)
	}
	var uses int
	for _, step := range job.Steps {
		for _, line := range strings.Split(step.Run, "\n") {
			if !strings.Contains(line, "setup-envtest\" use ") {
				continue
			}
			uses++
			if !strings.Contains(line, `--index "${ENVTEST_INDEX}"`) {
				t.Errorf("setup-envtest runs without the pinned index: %s", strings.TrimSpace(line))
			}
		}
	}
	if uses == 0 {
		t.Error("no step runs setup-envtest use")
	}
}

// executedLines is what a run script executes: its lines, trimmed, without blank lines and
// comments.
func executedLines(script string) []string {
	var lines []string
	for _, line := range strings.Split(script, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}
