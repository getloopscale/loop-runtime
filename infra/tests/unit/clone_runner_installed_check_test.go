// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// installedCheck runs clone-runner-installed-check.sh against a build cluster whose
// release has the state release and was installed with the values releaseValues, and
// whose three templates are the chart rendered with installedValues, each changed by
// its jq filter in edits. argo is what reading the argo namespace answers: "" for
// present.
func installedCheck(t *testing.T, beforeAPI bool, release, releaseValues, installedValues string, edits map[string]string, argo string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	realHelm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm is required: %v", err)
	}
	valuesFile := filepath.Join(dir, "installed-values.json")
	if err := os.WriteFile(valuesFile, []byte(installedValues), 0o600); err != nil {
		t.Fatal(err)
	}
	rendered, err := exec.Command(realHelm, "template", "loop-runtime-build-cwts", filepath.Join(repoRoot(), "charts", "loop-runtime-build-cwts"),
		"-n", "argo", "-f", valuesFile).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, cwt := range []string{"loop-runtime-clone", "loop-runtime-cache-save", "loop-runtime-cache-restore"} {
		edit := edits[cwt]
		if edit == "" {
			edit = "."
		}
		one := exec.Command("sh", "-c", "yq -o json -I0 'select(.kind == \"ClusterWorkflowTemplate\" and .metadata.name == \""+cwt+"\")' | jq "+shellQuote(edit))
		one.Stdin = strings.NewReader(string(rendered))
		b, err := one.Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, cwt+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "release-values.json"), []byte(releaseValues), 0o600); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{
		"helm": "#!/bin/sh\ncase \"$*\" in *\"-n argo status loop-runtime-build-cwts -o json\"*) printf '{\"info\":{\"status\":\"%s\"}}' \"$FAKE_RELEASE\" ;;\n" +
			"  *\"-n argo get values loop-runtime-build-cwts -o json\"*) cat \"$FAKE_DIR/release-values.json\" ;;\n" +
			"  template\\ *) exec " + realHelm + " \"$@\" ;; *) exit 1 ;; esac\n",
		"kubectl": "#!/bin/sh\ncase \"$*\" in\n" +
			"*\"get namespace argo\"*) case \"$FAKE_ARGO\" in \"\") echo namespace/argo ;; *) echo \"$FAKE_ARGO\" >&2; exit 1 ;; esac ;;\n" +
			"*\"--context build get clusterworkflowtemplate \"*) cat \"$FAKE_DIR/$5.json\" ;;\n" +
			"*) exit 1 ;; esac\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	state := filepath.Join(dir, "state.json")
	if err := os.WriteFile(state, []byte(`{"platformImages":{"tags":{"loopruntime-clone-runner":"develop-abc1234"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "clone-runner-installed-check.sh")}
	if beforeAPI {
		args = append(args, "--before-api")
	}
	args = append(args, "build", filepath.Join(repoRoot(), "infra", "helmfile", "environments", "staging.yaml"), state)
	cmd := exec.Command("bash", args...)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_RELEASE="+release, "FAKE_DIR="+dir, "FAKE_ARGO="+argo)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const pinnedRunner = "ghcr.io/getloopscale/loopruntime-clone-runner:develop-abc1234"

// releaseValues are the values a staging sync installs the release with: the pinned
// runner, the sources bucket and the cache bucket of the in-cluster MinIO.
var releaseValues = `{"images":{"cloneRunner":"` + pinnedRunner + `"},"sourceBucket":"loop-runtime-builds","cacheBucket":"loop-runtime-build-cache"}`

func withRunner(image string) string {
	return strings.Replace(releaseValues, pinnedRunner, image, 1)
}

// The runner checked before the core sync is the runner the environment pins; the
// templates the build sync installs must run it, and their release must be deployed.
func TestTheInstalledCloneTemplatesRunThePinnedRunner(t *testing.T) {
	if out, err := installedCheck(t, false, "deployed", releaseValues, releaseValues, nil, ""); err != nil {
		t.Fatalf("the check failed with the pinned runner installed: %v\n%s", err, out)
	}
	other := "ghcr.io/getloopscale/loopruntime-clone-runner:develop-0000000"
	for name, tc := range map[string]struct{ release, releaseValues, installed string }{
		"a release that failed":                          {"failed", releaseValues, releaseValues},
		"a release pending an upgrade":                   {"pending-upgrade", releaseValues, releaseValues},
		"a release installed with another runner":        {"deployed", withRunner(other), withRunner(other)},
		"templates with another runner than the release": {"deployed", releaseValues, withRunner(other)},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := installedCheck(t, false, tc.release, tc.releaseValues, tc.installed, nil, "")
			if err == nil || !strings.Contains(out, "clone-runner-installed-check") {
				t.Fatalf("the check passed with %s: %v\n%s", name, err, out)
			}
		})
	}
}

// The pinned image is not enough: each of the three templates must be, field for
// field, what the chart renders with the release's values. These are the changes a
// projection of the clone step missed.
func TestTheInstalledTemplatesMatchTheChartWholly(t *testing.T) {
	clone := `(.spec.templates[] | select(.name == "clone-repo"))`
	mounts := `(.spec.templates[] | .container.volumeMounts[]? | select(.mountPath == "/workspace"))`
	for name, tc := range map[string]struct{ cwt, edit string }{
		"a clone parameter missing":          {"loop-runtime-clone", clone + `.inputs.parameters |= map(select(.name != "source-size"))`},
		"no source-unpack in the clone":      {"loop-runtime-clone", clone + `.container.command[2] |= sub("source-unpack --archive"; "tar -xzf")`},
		"the clone in another bucket":        {"loop-runtime-clone", clone + `.container.command[2] |= gsub("loop-runtime-builds"; "another-bucket")`},
		"the download to another path":       {"loop-runtime-clone", clone + `.container.command[2] |= gsub("/tmp/source.tar.gz"; "/tmp/elsewhere.tar.gz")`},
		"the clone ends before the download": {"loop-runtime-clone", clone + `.container.command[2] |= sub("\n"; "\nexit 0\n")`},
		"the workspace on another mount":     {"loop-runtime-clone", clone + `.container.volumeMounts[0].mountPath = "/workspace"`},
		"cache-restore without subPath":      {"loop-runtime-cache-restore", mounts + ` |= del(.subPath)`},
		"cache-save without subPath":         {"loop-runtime-cache-save", mounts + ` |= del(.subPath)`},
		"cache-save in another bucket":       {"loop-runtime-cache-save", `walk(if type == "string" then gsub("loop-runtime-build-cache"; "another-bucket") else . end)`},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := installedCheck(t, false, "deployed", releaseValues, releaseValues, map[string]string{tc.cwt: tc.edit}, "")
			if err == nil || !strings.Contains(out, tc.cwt+" is not the one the chart renders") {
				t.Fatalf("the check passed with %s: %v\n%s", name, err, out)
			}
		})
	}
}

// Before the API moves, a build cluster with no argo namespace has nothing that runs a
// build, so the check passes; any other failure to read the cluster does not.
func TestTheCloneCheckBeforeTheAPIPassesOnlyWithoutABuildRelease(t *testing.T) {
	if out, err := installedCheck(t, true, "", releaseValues, releaseValues, nil, `Error from server (NotFound): namespaces "argo" not found`); err != nil {
		t.Fatalf("the check refused a build cluster with no release yet: %v\n%s", err, out)
	}
	if out, err := installedCheck(t, true, "", releaseValues, releaseValues, nil, "Unable to connect to the server: dial tcp: i/o timeout"); err == nil {
		t.Fatalf("the check passed a build cluster it could not read:\n%s", out)
	}
	if out, err := installedCheck(t, true, "failed", releaseValues, releaseValues, nil, ""); err == nil {
		t.Fatalf("the check passed before the API with a failed release:\n%s", out)
	}
}

// A clone template release that does not install fails the build sync: the routes run it
// before the API moves, and a failure helmfile let pass would leave the API ahead of the
// templates.
func TestTheCloneTemplateReleaseFailsTheSync(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helmfile", "build.helmfile.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(raw), "  - name: loop-runtime-build-cwts\n")
	if !found {
		t.Fatal("build.helmfile.yaml.gotmpl has no loop-runtime-build-cwts release")
	}
	release, _, _ := strings.Cut(after, "\n  - name: ")
	if strings.Contains(release, "continueOnError") {
		t.Fatalf("the loop-runtime-build-cwts release continues on error:\n%s", release)
	}
}
