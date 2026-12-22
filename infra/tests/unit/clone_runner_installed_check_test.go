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
// release has the state release, whose cache templates run images, and whose clone
// template is the chart's, rendered with cloneImage and changed by the jq filter
// cloneEdit. argo is what reading the argo namespace answers: "" for present.
func installedCheck(t *testing.T, beforeAPI bool, release, images, cloneImage, cloneEdit, argo string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	realHelm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm is required: %v", err)
	}
	clone := filepath.Join(dir, "clone.json")
	rendered, err := exec.Command(realHelm, "template", "x", filepath.Join(repoRoot(), "charts", "loop-runtime-build-cwts"),
		"--show-only", "templates/cwt-clone.yaml", "--set-string", "images.cloneRunner="+cloneImage).Output()
	if err != nil {
		t.Fatal(err)
	}
	asJSON := exec.Command("sh", "-c", "yq -o json | jq "+shellQuote(cloneEdit))
	asJSON.Stdin = strings.NewReader(string(rendered))
	b, err := asJSON.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clone, b, 0o600); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{
		"helm": "#!/bin/sh\ncase \"$*\" in *\"-n argo status loop-runtime-build-cwts -o json\"*) printf '{\"info\":{\"status\":\"%s\"}}' \"$FAKE_RELEASE\" ;;\n" +
			"  template\\ *) exec " + realHelm + " \"$@\" ;; *) exit 1 ;; esac\n",
		"kubectl": "#!/bin/sh\ncase \"$*\" in\n" +
			"*\"get namespace argo\"*) case \"$FAKE_ARGO\" in \"\") echo namespace/argo ;; *) echo \"$FAKE_ARGO\" >&2; exit 1 ;; esac ;;\n" +
			"*\"--context build get clusterworkflowtemplate loop-runtime-clone \"*) cat \"$FAKE_CLONE\" ;;\n" +
			"*\"--context build get clusterworkflowtemplate \"*)\n" +
			"  printf '{\"spec\":{\"templates\":['; sep=''; for i in $FAKE_IMAGES; do printf '%s{\"container\":{\"image\":\"%s\"}}' \"$sep\" \"$i\"; sep=,; done; printf ']}}' ;;\n" +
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
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_RELEASE="+release, "FAKE_IMAGES="+images,
		"FAKE_CLONE="+clone, "FAKE_ARGO="+argo)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const pinnedRunner = "ghcr.io/getloopscale/loopruntime-clone-runner:develop-abc1234"

// The runner checked before the core sync is the runner the environment pins; the
// templates the build sync installs must run it, and their release must be deployed.
func TestTheInstalledCloneTemplatesRunThePinnedRunner(t *testing.T) {
	if out, err := installedCheck(t, false, "deployed", pinnedRunner, pinnedRunner, ".", ""); err != nil {
		t.Fatalf("the check failed with the pinned runner installed: %v\n%s", err, out)
	}
	for name, tc := range map[string]struct{ release, images, clone string }{
		"a release that failed":          {"failed", pinnedRunner, pinnedRunner},
		"a release pending an upgrade":   {"pending-upgrade", pinnedRunner, pinnedRunner},
		"templates with another runner":  {"deployed", "ghcr.io/getloopscale/loopruntime-clone-runner:develop-0000000", pinnedRunner},
		"templates with a second runner": {"deployed", pinnedRunner + " ghcr.io/getloopscale/loopruntime-clone-runner:develop-0000000", pinnedRunner},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := installedCheck(t, false, tc.release, tc.images, tc.clone, ".", "")
			if err == nil || !strings.Contains(out, "clone-runner-installed-check") {
				t.Fatalf("the check passed with %s: %v\n%s", name, err, out)
			}
		})
	}
}

// A clone template with the pinned image is not enough: an older release with the
// right image and another command, parameter or mount does not open the sources the
// API publishes the way the API expects.
func TestTheInstalledCloneStepMatchesTheChartsContract(t *testing.T) {
	step := `(.spec.templates[] | select(.name == "clone-repo"))`
	for name, edit := range map[string]string{
		"a parameter missing":                    step + `.inputs.parameters |= map(select(.name != "source-size"))`,
		"a parameter renamed":                    step + `.inputs.parameters |= map(if .name == "source-object" then .name = "source-key" else . end)`,
		"no source-unpack":                       step + `.container.command[2] |= sub("source-unpack --archive"; "tar -xzf")`,
		"source-unpack without size":             step + `.container.command[2] |= sub(" --size \"\\$\\{SIZE\\}\""; "")`,
		"another destination":                    step + `.container.command[2] |= sub("--dest /volume/source"; "--dest /volume/src")`,
		"the digest read from another parameter": step + `.container.command[2] |= sub("DIGEST=\"\\{\\{inputs.parameters.source-digest"; "DIGEST=\"{{inputs.parameters.source-object")`,
		"the workspace on a subPath":             step + `.container.volumeMounts[0].subPath = "source"`,
		"the workspace elsewhere":                step + `.container.volumeMounts[0].mountPath = "/workspace"`,
		"another shell":                          step + `.container.command[0] = "bash"`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := installedCheck(t, false, "deployed", pinnedRunner, pinnedRunner, edit, "")
			if err == nil || !strings.Contains(out, "clone step") {
				t.Fatalf("the check passed with %s: %v\n%s", name, err, out)
			}
		})
	}
}

// Before the API moves, a build cluster with no argo namespace has nothing that runs a
// build, so the check passes; any other failure to read the cluster does not.
func TestTheCloneCheckBeforeTheAPIPassesOnlyWithoutABuildRelease(t *testing.T) {
	if out, err := installedCheck(t, true, "", "", pinnedRunner, ".", `Error from server (NotFound): namespaces "argo" not found`); err != nil {
		t.Fatalf("the check refused a build cluster with no release yet: %v\n%s", err, out)
	}
	if out, err := installedCheck(t, true, "", "", pinnedRunner, ".", "Unable to connect to the server: dial tcp: i/o timeout"); err == nil {
		t.Fatalf("the check passed a build cluster it could not read:\n%s", out)
	}
	if out, err := installedCheck(t, true, "failed", pinnedRunner, pinnedRunner, ".", ""); err == nil {
		t.Fatalf("the check passed before the API with a failed release:\n%s", out)
	}
}
