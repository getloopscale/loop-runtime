// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The emulator e2e ran aws-emulator v0.2.0 and kind v0.31.0 after staging moved to v0.5.1
// and v0.33.0 (#956), because the workflow kept its own copy of the pins (#957). It now
// reads them from taskfiles/staging.yml; these tests fail when the two can drift again.

// The pins the workflow takes from the staging taskfile.
var emulatorE2EPins = []string{"EMULATOR_REPOSITORY", "EMULATOR_VERSION", "EMULATOR_SHA256", "KIND_VERSION", "KIND_SHA256"}

const emulatorE2EPinsStepID = "pins"

type emulatorE2EStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

type emulatorE2EWorkflow struct {
	Env  map[string]string `yaml:"env"`
	Jobs map[string]struct {
		Env   map[string]string `yaml:"env"`
		Steps []emulatorE2EStep    `yaml:"steps"`
	} `yaml:"jobs"`
}

func readEmulatorE2EWorkflow(t *testing.T) ([]byte, emulatorE2EWorkflow) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "aws-emulator-e2e.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf emulatorE2EWorkflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	return raw, wf
}

func stagingTaskfileVars(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file taskfile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file.Vars
}

// Runs the workflow's pins step against the repository, as the job does, and compares what
// it exports with the staging taskfile.
func TestAWSEmulatorE2EReadsItsPinsFromTheStagingTaskfile(t *testing.T) {
	_, wf := readEmulatorE2EWorkflow(t)
	var step *emulatorE2EStep
	for _, job := range wf.Jobs {
		for i := range job.Steps {
			if job.Steps[i].ID == emulatorE2EPinsStepID {
				step = &job.Steps[i]
			}
		}
	}
	if step == nil {
		t.Fatalf("no step with id %q reads the pins from taskfiles/staging.yml", emulatorE2EPinsStepID)
	}
	if _, err := exec.LookPath("yq"); err != nil {
		t.Fatal("the pins step needs yq, which the hosted runner and this test's CI job have: install mikefarah/yq v4")
	}

	githubEnv := filepath.Join(t.TempDir(), "github_env")
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "GITHUB_ENV="+githubEnv)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the pins step failed: %v\n%s", err, out)
	}
	exported := map[string]string{}
	f, err := os.Open(githubEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if name, value, ok := strings.Cut(scanner.Text(), "="); ok {
			exported[name] = value
		}
	}

	staging := stagingTaskfileVars(t)
	for _, name := range emulatorE2EPins {
		want, _ := staging[name].(string)
		if want == "" {
			t.Errorf("taskfiles/staging.yml has no vars.%s", name)
			continue
		}
		if got := exported[name]; got != want {
			t.Errorf("the pins step exports %s=%q, taskfiles/staging.yml has %q", name, got, want)
		}
	}
}

var (
	literalSHA256         = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	literalReleaseVersion = regexp.MustCompile(`releases/download/v[0-9]`)
)

// A pin written into the workflow again, at any env level or in a URL, is a second source.
func TestAWSEmulatorE2EKeepsNoPinOfItsOwn(t *testing.T) {
	raw, wf := readEmulatorE2EWorkflow(t)
	envs := map[string]map[string]string{"workflow": wf.Env}
	for jobName, job := range wf.Jobs {
		envs["job "+jobName] = job.Env
		for _, step := range job.Steps {
			envs["step "+step.Name] = step.Env
		}
	}
	for where, env := range envs {
		for _, name := range emulatorE2EPins {
			if _, ok := env[name]; ok {
				t.Errorf("%s sets %s; it must come from taskfiles/staging.yml", where, name)
			}
		}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if literalSHA256.MatchString(line) || literalReleaseVersion.MatchString(line) {
			t.Errorf("the workflow pins a release or a SHA-256 of its own: %s", strings.TrimSpace(line))
		}
	}
}

// Every file the workflow downloads is checked against a pinned SHA-256 the pins step
// exported, before it runs.
func TestAWSEmulatorE2EChecksEveryDownloadAgainstAPin(t *testing.T) {
	_, wf := readEmulatorE2EWorkflow(t)
	pinned := func(line string) bool {
		for _, name := range emulatorE2EPins {
			if strings.HasSuffix(name, "_SHA256") && (strings.Contains(line, "$"+name) || strings.Contains(line, "${"+name+"}")) {
				return true
			}
		}
		return false
	}
	downloads := 0
	for _, job := range wf.Jobs {
		for _, step := range job.Steps {
			lines := scriptLines(step.Run)
			for _, d := range downloadsIn(lines) {
				downloads++
				if !checkedLater(lines, d, pinned) {
					t.Errorf("step %q downloads %s with no later `sha256sum` check against a pinned SHA-256:\n  %s", step.Name, d.output, d.text)
				}
			}
		}
	}
	if downloads < 2 {
		t.Errorf("found %d downloads in the workflow, want the emulator and kind", downloads)
	}
}
