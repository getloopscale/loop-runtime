// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// #1861 moved EMULATOR_VERSION to v0.5.8 and kept the v0.5.7 sums; CI passed and the next
// staging rebuild stopped at the checksum after staging:down (#1864). infra/tools/emulator-pins.sh
// compares the two sums with the .sha256 assets of the pinned release. A stand-in server plays
// the release: assets maps an asset name to its body, and a name it lacks answers 404.

const (
	emulatorV057Sum    = "531275395e633e573e8317aeee9ee2dd8ffd16752ebd0cb0971d4862cdf55dd0"
	provisionerV057Sum = "f2ed99cf9fb58eb0a3bd1a0c8c6b5a075b8dbbdc1da63297d386c80c18d02563"
	emulatorV058Sum    = "6dec37cc9af8f74161824262767d28eeb59710e7bdc80b75ea335ae864c973c5"
	provisionerV058Sum = "b4c1947be83040d8da661820676fe8660734f3d7e7a13e021f5a2e2e57bfdcdb"
)

type emulatorRelease struct {
	repository, version string
	assets              map[string]string
	hang                bool
}

func (rel emulatorRelease) serve(t *testing.T) string {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rel.hang {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		prefix := "/" + rel.repository + "/releases/download/" + rel.version + "/"
		body, ok := rel.assets[strings.TrimPrefix(r.URL.Path, prefix)]
		if !strings.HasPrefix(r.URL.Path, prefix) || !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL
}

func publishedSums(emulator, provisioner string) map[string]string {
	return map[string]string{
		"aws-emulator-fork-linux-x64.sha256": emulator + "  aws-emulator-fork-linux-x64\n",
		"eks-provisioner-linux-x64.sha256":   provisioner + "  eks-provisioner-linux-x64\n",
	}
}

func writeEmulatorTaskfile(t *testing.T, version, emulator, provisioner string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "staging.yml")
	content := "version: '3'\n\nvars:\n" +
		"  EMULATOR_REPOSITORY: paulohenriquevn/aws-emulator\n" +
		"  EMULATOR_VERSION: " + version + "\n" +
		"  EMULATOR_SHA256: " + emulator + "\n" +
		"  PROVISIONER_SHA256: " + provisioner + "\n" +
		"  EMULATOR_DIR: /opt/aws-emulator/{{.EMULATOR_VERSION}}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runEmulatorPins(t *testing.T, taskfile, baseURL, timeout string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "emulator-pins.sh"))
	cmd.Env = append(os.Environ(), "STAGING_TASKFILE="+taskfile, "EMULATOR_RELEASE_BASE_URL="+baseURL,
		"EMULATOR_PINS_TIMEOUT="+timeout)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The repository's own taskfile, read as YAML here and by the script's own parser there,
// against a release that publishes the very sums it pins at the path it names.
func TestEmulatorPinsPassOnTheStagingTaskfile(t *testing.T) {
	vars := stagingTaskfileVars(t)
	str := func(name string) string {
		v, ok := vars[name].(string)
		if !ok || v == "" {
			t.Fatalf("taskfiles/staging.yml has no %s", name)
		}
		return v
	}
	url := emulatorRelease{
		repository: str("EMULATOR_REPOSITORY"), version: str("EMULATOR_VERSION"),
		assets: publishedSums(str("EMULATOR_SHA256"), str("PROVISIONER_SHA256")),
	}.serve(t)
	taskfile := filepath.Join(repoRoot(), "taskfiles", "staging.yml")
	if out, err := runEmulatorPins(t, taskfile, url, "10"); err != nil {
		t.Fatalf("the check refused the staging taskfile against the release it pins: %v\n%s", err, out)
	}
}

func TestEmulatorPinsRefuseAVersionBumpThatKeptTheOldSums(t *testing.T) {
	url := emulatorRelease{repository: "paulohenriquevn/aws-emulator", version: "v0.5.8",
		assets: publishedSums(emulatorV058Sum, provisionerV058Sum)}.serve(t)
	taskfile := writeEmulatorTaskfile(t, "v0.5.8", emulatorV057Sum, provisionerV057Sum)
	out, err := runEmulatorPins(t, taskfile, url, "10")
	if err == nil {
		t.Fatalf("the check passed v0.5.8 pinned with the v0.5.7 sums:\n%s", out)
	}
	for _, want := range []string{
		"EMULATOR_SHA256 is " + emulatorV057Sum, emulatorV058Sum,
		"PROVISIONER_SHA256 is " + provisionerV057Sum, provisionerV058Sum,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the refusal does not name %q:\n%s", want, out)
		}
	}
}

func TestEmulatorPinsRefuseOneStaleSum(t *testing.T) {
	url := emulatorRelease{repository: "paulohenriquevn/aws-emulator", version: "v0.5.8",
		assets: publishedSums(emulatorV058Sum, provisionerV058Sum)}.serve(t)
	taskfile := writeEmulatorTaskfile(t, "v0.5.8", emulatorV058Sum, provisionerV057Sum)
	out, err := runEmulatorPins(t, taskfile, url, "10")
	if err == nil || !strings.Contains(out, "PROVISIONER_SHA256 is "+provisionerV057Sum) {
		t.Fatalf("err = %v, want a refusal of PROVISIONER_SHA256:\n%s", err, out)
	}
}

func TestEmulatorPinsFailWhenAReleaseAssetIsMissing(t *testing.T) {
	assets := publishedSums(emulatorV058Sum, provisionerV058Sum)
	delete(assets, "eks-provisioner-linux-x64.sha256")
	url := emulatorRelease{repository: "paulohenriquevn/aws-emulator", version: "v0.5.8", assets: assets}.serve(t)
	taskfile := writeEmulatorTaskfile(t, "v0.5.8", emulatorV058Sum, provisionerV058Sum)
	out, err := runEmulatorPins(t, taskfile, url, "10")
	if err == nil || !strings.Contains(out, "cannot read eks-provisioner-linux-x64.sha256") {
		t.Fatalf("err = %v, want a failure naming the missing asset:\n%s", err, out)
	}
}

func TestEmulatorPinsFailWhenAnAssetIsNotASum(t *testing.T) {
	assets := publishedSums(emulatorV058Sum, provisionerV058Sum)
	assets["aws-emulator-fork-linux-x64.sha256"] = "<html>Not Found</html>"
	url := emulatorRelease{repository: "paulohenriquevn/aws-emulator", version: "v0.5.8", assets: assets}.serve(t)
	taskfile := writeEmulatorTaskfile(t, "v0.5.8", emulatorV058Sum, provisionerV058Sum)
	out, err := runEmulatorPins(t, taskfile, url, "10")
	if err == nil || !strings.Contains(out, "does not start with a SHA-256") {
		t.Fatalf("err = %v, want a refusal of a body that is not a sum:\n%s", err, out)
	}
}

func TestEmulatorPinsFailWithinTheTimeoutWhenTheReleaseHangs(t *testing.T) {
	url := emulatorRelease{repository: "paulohenriquevn/aws-emulator", version: "v0.5.8", hang: true}.serve(t)
	taskfile := writeEmulatorTaskfile(t, "v0.5.8", emulatorV058Sum, provisionerV058Sum)
	start := time.Now()
	out, err := runEmulatorPins(t, taskfile, url, "1")
	if err == nil || !strings.Contains(out, "1s limit") {
		t.Fatalf("err = %v, want a failure naming the time limit:\n%s", err, out)
	}
	// Two assets, three attempts each with curl's backoff between them: far below a minute.
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("the check took %s against a release that never answers", elapsed)
	}
}

// ci.yml runs the check on a pull request that changes the taskfile, the script or ci.yml, and
// `CI gate` requires it there and nowhere else.
func TestCIRunsTheEmulatorPinCheckWhenAPullRequestChangesTheTaskfile(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	changes := jobs["changes"]
	if changes.Outputs["emulator_pins"] == "" {
		t.Fatal("the changes job has no emulator_pins output")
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
	for _, path := range []string{"taskfiles/staging.yml", "infra/tools/emulator-pins.sh"} {
		if !slices.Contains(parsed["emulator_pins"], path) {
			t.Errorf("the emulator_pins filter does not list %s: %v", path, parsed["emulator_pins"])
		}
	}
	job, ok := jobs["emulator-pins"]
	if !ok {
		t.Fatal("ci.yml has no emulator-pins job")
	}
	if !slices.Contains(toStrings(job.Needs), "changes") || !strings.Contains(job.If, "needs.changes.outputs.emulator_pins == 'true'") {
		t.Errorf("emulator-pins must run when the changes job says the pins changed: needs %v, if %q", job.Needs, job.If)
	}
	var runs bool
	for _, step := range job.Steps {
		runs = runs || strings.Contains(step.Run, "infra/tools/emulator-pins.sh")
	}
	if !runs {
		t.Error("the emulator-pins job does not run infra/tools/emulator-pins.sh")
	}
	if !slices.Contains(toStrings(jobs["ci-gate"].Needs), "emulator-pins") {
		t.Errorf("CI gate does not need emulator-pins: %v", jobs["ci-gate"].Needs)
	}
}

func TestCIGateRequiresTheEmulatorPinCheckOnlyWhenThePinsChanged(t *testing.T) {
	for _, c := range []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"pins changed, check green", map[string]string{"EMULATOR_PINS_CHANGED": "true", "EMULATOR_PINS": "success"}, false},
		{"pins changed, check red", map[string]string{"EMULATOR_PINS_CHANGED": "true", "EMULATOR_PINS": "failure"}, true},
		{"pins changed, check skipped", map[string]string{"EMULATOR_PINS_CHANGED": "true", "EMULATOR_PINS": "skipped"}, true},
		{"pins unchanged, check skipped", map[string]string{"EMULATOR_PINS_CHANGED": "false", "EMULATOR_PINS": "skipped"}, false},
		{"pins unchanged, check ran", map[string]string{"EMULATOR_PINS_CHANGED": "false", "EMULATOR_PINS": "success"}, true},
		{"a push to develop, check skipped", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "CHANGES": "skipped", "EMULATOR_PINS_CHANGED": "", "EMULATOR_PINS": "skipped", "FORMAL": "success", "FORMAL_CHANGED": ""}, false},
	} {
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
