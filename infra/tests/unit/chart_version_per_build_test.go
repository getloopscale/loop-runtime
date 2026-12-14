// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A published chart version names one content.
//
// The artifacts workflow pushes every chart on each develop push that touches charts/ and on
// each v* tag. It packaged them with the `version` of Chart.yaml, which nobody bumps, so every
// run overwrote the same OCI tag: loop-runtime-api 0.2.0 held whatever the last run pushed, and
// a release chart could not be told apart from a develop one (#495). The version now comes from
// the build: the tag on a release, a prerelease with the run number and commit everywhere else.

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

func releaseArtifactsChartSteps(t *testing.T) []forgeStep {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), releaseArtifactsWorkflow))
	if err != nil {
		t.Fatalf("%s: cannot read the workflow this test guards: %v", releaseArtifactsWorkflow, err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []forgeStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("%s is not valid YAML: %v", releaseArtifactsWorkflow, err)
	}
	job, ok := wf.Jobs["charts"]
	if !ok {
		t.Fatalf("%s: no `charts` job", releaseArtifactsWorkflow)
	}
	return job.Steps
}

func chartStepByID(t *testing.T, id string) forgeStep {
	t.Helper()
	for _, s := range releaseArtifactsChartSteps(t) {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("%s: the charts job has no step with id %q", releaseArtifactsWorkflow, id)
	return forgeStep{}
}

// runChartVersion runs the `chart-version` step the way the runner does, with the event
// values the step reads from its env, and returns the version it wrote and the step's error.
func runChartVersion(t *testing.T, refType, refName, runNumber, sha string) (string, error) {
	t.Helper()
	step := chartStepByID(t, "chart-version")
	out := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Env = append(os.Environ(),
		"GITHUB_OUTPUT="+out,
		"REF_TYPE="+refType,
		"REF_NAME="+refName,
		"RUN_NUMBER="+runNumber,
		"SHA="+sha,
	)
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Logf("chart-version output:\n%s", combined)
		return "", err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("chart-version wrote no outputs: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "version="); ok {
			return v, nil
		}
	}
	t.Fatalf("chart-version wrote no `version` output:\n%s", data)
	return "", nil
}

// SemVer 2.0 without build metadata. Helm stores `+` as `_` in an OCI tag, and two versions
// that differ only in build metadata have the same precedence, so the step never emits one.
var semverNoBuild = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

func TestAReleaseTagPublishesTheChartsAtTheTagVersion(t *testing.T) {
	got, err := runChartVersion(t, "tag", "v0.5.0", "900", "deec886aa1b2c3d4e5f60718293a4b5c6d7e8f90")
	if err != nil {
		t.Fatalf("chart-version failed for tag v0.5.0: %v", err)
	}
	if got != "0.5.0" {
		t.Errorf("tag v0.5.0 gives chart version %q, want 0.5.0", got)
	}
}

func TestADevelopBuildPublishesAPrereleaseNamedByRunAndCommit(t *testing.T) {
	// A commit whose short hash is all digits with a leading zero: as a bare prerelease
	// identifier it would be invalid SemVer, and helm package would refuse it.
	got, err := runChartVersion(t, "branch", "develop", "812", "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("chart-version failed for a develop push: %v", err)
	}
	if got != "0.0.0-develop.812.g0123456" {
		t.Errorf("develop run 812 at 0123456 gives chart version %q, want 0.0.0-develop.812.g0123456", got)
	}
	if !semverNoBuild.MatchString(got) {
		t.Errorf("chart version %q is not SemVer 2.0 without build metadata", got)
	}
}

func TestTwoDevelopBuildsNeverShareAChartVersion(t *testing.T) {
	first, err := runChartVersion(t, "branch", "develop", "812", "aaaaaaa000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	second, err := runChartVersion(t, "branch", "develop", "813", "bbbbbbb000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Errorf("two develop builds of different commits both publish chart version %q", first)
	}
}

func TestADispatchFromABranchNamesItsChannel(t *testing.T) {
	got, err := runChartVersion(t, "branch", "fix/chart_versions", "7", "abcdef0000000000000000000000000000000000")
	if err != nil {
		t.Fatalf("chart-version failed for a dispatch from fix/chart_versions: %v", err)
	}
	if got != "0.0.0-fix-chart-versions.7.gabcdef0" {
		t.Errorf("dispatch from fix/chart_versions gives %q, want 0.0.0-fix-chart-versions.7.gabcdef0", got)
	}
}

func TestATagThatIsNotSemverFailsTheRun(t *testing.T) {
	if got, err := runChartVersion(t, "tag", "v1.2", "1", "abcdef0000000000000000000000000000000000"); err == nil {
		t.Errorf("tag v1.2 produced chart version %q; the step must fail instead of pushing a version helm cannot order", got)
	}
}

func TestEveryChartIsPackagedWithTheBuildVersion(t *testing.T) {
	var pkg forgeStep
	for _, s := range releaseArtifactsChartSteps(t) {
		if s.Name == "Package + push the charts (OCI)" {
			pkg = s
		}
	}
	if pkg.Run == "" {
		t.Fatalf("%s: the charts job has no `Package + push the charts (OCI)` step", releaseArtifactsWorkflow)
	}
	if got := strings.TrimSpace(pkg.Env["CHART_VERSION"]); got != "${{ steps.chart-version.outputs.version }}" {
		t.Errorf("the package step reads CHART_VERSION from %q, want the chart-version step's output", got)
	}
	if !regexp.MustCompile(`helm package "\$c" -d /tmp/charts --version "\$CHART_VERSION"`).MatchString(pkg.Run) {
		t.Errorf("helm package does not take --version \"$CHART_VERSION\", so the chart keeps the Chart.yaml version:\n%s", pkg.Run)
	}
}
