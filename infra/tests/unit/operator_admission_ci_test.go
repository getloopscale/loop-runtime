// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The admission contract of cell delivery runs against a real API server in ci.yml's
// operator-admission job, and `CI gate`, the one required check, requires it green on
// every full-tier event: it needs no secret, so a fork's pull request into main runs it too.
// A pull request into develop leaves it to the merge queue.

func TestCIGateRequiresTheOperatorAdmissionJob(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"green", map[string]string{"OPERATOR_ADMISSION": "success"}, false},
		{"green on a fork", map[string]string{"OPERATOR_ADMISSION": "success", "IS_FORK": "true", "GO": "skipped", "TENANT": "skipped"}, false},
		{"red", map[string]string{"OPERATOR_ADMISSION": "failure"}, true},
		{"the envtest archive failed to download", map[string]string{"ENVTEST_CACHE": "failure", "OPERATOR_ADMISSION": "skipped"}, true},
		{"the envtest cache job skipped", map[string]string{"ENVTEST_CACHE": "skipped"}, true},
		{"cancelled", map[string]string{"OPERATOR_ADMISSION": "cancelled"}, true},
		{"skipped", map[string]string{"OPERATOR_ADMISSION": "skipped"}, true},
		{"skipped on a fork", map[string]string{"OPERATOR_ADMISSION": "skipped", "IS_FORK": "true", "GO": "skipped", "TENANT": "skipped"}, true},
		{"no result", map[string]string{"OPERATOR_ADMISSION": ""}, true},
		{"green with a shard that never ran", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_WORKLOADS": ""}, true},
		{"green with the admission shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_ADMISSION": ""}, true},
		{"green with the workloads-apply shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_WORKLOADS_APPLY": ""}, true},
		{"green with the controllers-units shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_CONTROLLERS_UNITS": ""}, true},
		{"green with the controllers-tenant shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_CONTROLLERS_TENANT": ""}, true},
		{"green with the controllers-routes shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_CONTROLLERS_ROUTES": ""}, true},
		{"green with the first deliveryadmission shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_DELIVERYADMISSION_0": ""}, true},
		{"green with a shard of the deliveryadmission mutants silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_DELIVERYADMISSION_2": ""}, true},
		{"green with a shard of the barrier mutants silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_BARRIER_1": ""}, true},
		{"green with the first releaseapply shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_RELEASEAPPLY_0": ""}, true},
		{"green with a shard of the releaseapply mutants silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_RELEASEAPPLY_3": ""}, true},
		{"green with the last releaseapply shard silent", map[string]string{"OPERATOR_ADMISSION": "success", "OPERATOR_ADMISSION_RELEASEAPPLY_15": ""}, true},
		{"skipped on a pull request into develop", map[string]string{"FULL_TIER": "false", "OPERATOR_ADMISSION": "skipped"}, false},
		{"ran on a pull request into develop", map[string]string{"FULL_TIER": "false", "OPERATOR_ADMISSION": "success"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Every case runs on the full tier (a merge group) unless it says otherwise.
			env := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped", "IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success"}
			for k, v := range c.env {
				env[k] = v
			}
			if env["IS_FORK"] == "true" {
				// A fork's pull request into main: the full tier, no secret.
				env["IS_PR"], env["EVENT"], env["PRIOR_VERDICT"], env["TREE_REUSED"], env["FORMAL_REUSED"] = "true", "pull_request", "skipped", "", ""
				env["SOURCE_IMAGES"], env["RACE"], env["MATRIX_ISSUES"], env["CHANGES"] = "skipped", "skipped", "skipped", "success"
				env["CHANGELOG_FRAGMENTS_REQUIRED"], env["CHANGELOG_FRAGMENTS"], env["FORMAL"] = "false", "skipped", "skipped"
				env["CLONE_RUNNER"], env["OPERATOR_KIND"], env["OPERATOR_KIND_CHANGED"] = "success", "skipped", "false"
			}
			if env["FULL_TIER"] == "false" {
				env["IS_PR"], env["EVENT"], env["PRIOR_VERDICT"], env["TREE_REUSED"], env["FORMAL_REUSED"], env["CHANGES"] = "true", "pull_request", "skipped", "", "", "success"
				env["FORMAL"] = "skipped"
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
	// It runs on every event, after envtest-cache, unless prior-verdict found the tree already
	// verified (ci_prior_verdict_test.go) or reused its verdict in a merge group
	// (ci_job_reuse_test.go).
	// Not on a draft, nor on a pull request into develop, where the operators job tests the
	// affected packages and the merge queue runs this one.
	wantIf := "github.event.pull_request.draft != true && (!cancelled() && needs.envtest-cache.result == 'success' && needs.prior-verdict.outputs.tree != 'reused' && needs.prior-verdict.outputs.operator_admission != 'reused' && (github.event_name != 'pull_request' || github.base_ref == 'main'))"
	if job.If != wantIf || !slices.Equal(toStrings(job.Needs), []string{"envtest-cache", "prior-verdict"}) {
		t.Errorf("operator-admission must run on every full-tier event after envtest-cache, unless the tree was verified: if %q, needs %v", job.If, job.Needs)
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
	var installs, runs bool
	for _, step := range job.Steps {
		if step.Uses != "" && !strings.HasPrefix(step.Uses, "./") && !regexp.MustCompile(`@[0-9a-f]{40}( |$)`).MatchString(step.Uses) {
			t.Errorf("step %q uses %q, not pinned to a commit SHA", step.Name, step.Uses)
		}
		installs = installs || strings.Contains(step.Run, "infra/tools/install-envtest.sh \"${ENVTEST_K8S_VERSION}\"") && strings.Contains(step.Run, "KUBEBUILDER_ASSETS=")
		runs = runs || slices.Equal(executedLines(step.Run), []string{"set -euo pipefail", `read -ra packages <<<"${PACKAGES}"`, `plan=$(bash ../.github/scripts/scoped_mutants.sh operators .. "${CHANGES:?the changes of the merge group, or all}" "${RUN:--}" "${packages[@]}")`,
			"rc=0",
			`while IFS='|' read -r skip listed; do`,
			`[ -n "$listed" ] || continue`,
			`read -ra group <<<"${listed}"`,
			`go test -count=1 -v ${RUN:+-run "${RUN}"} ${skip:+-skip "${skip}"} "${group[@]}" || rc=1`,
			`done <<<"$plan"`,
			`exit "$rc"`}) &&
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
		"./internal/exclusion/", "./internal/deliveryagent/", "./internal/scalebounds/", "./internal/health/", "./internal/releaseapply/", "./internal/envtestguard/...", "./internal/mutationtest/", "./cmd/cell-operator/"} {
		if !shards[pkg] {
			t.Errorf("no shard of operator-admission runs %s", pkg)
		}
	}
	if !installs {
		t.Error("no step installs the envtest binaries of ENVTEST_K8S_VERSION and exports KUBEBUILDER_ASSETS")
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

// releaseapplyShards is how many shards of operator-admission run the releaseapply package's
// mutants: in four, shard 0 reached go test's 600s in a merge group (2026-12-30).
const releaseapplyShards = 16

// releaseapplyShardOutputs are the variables CI gate reads the releaseapply shards' reports
// from, one per shard.
func releaseapplyShardOutputs() []string {
	names := make([]string, releaseapplyShards)
	for i := range names {
		names[i] = fmt.Sprintf("OPERATOR_ADMISSION_RELEASEAPPLY_%d", i)
	}
	return names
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
