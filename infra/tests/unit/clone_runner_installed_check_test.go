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

// The runner checked before the core sync is the runner the environment pins; the build
// sync then installs the clone templates. clone-runner-installed-check.sh proves after
// that sync that the installed templates run that runner and that their release is
// deployed, so a failed release or a template left with another runner fails the deploy.
func TestTheInstalledCloneTemplatesRunThePinnedRunner(t *testing.T) {
	const pinned = "ghcr.io/getloopscale/loopruntime-clone-runner:develop-abc1234"
	run := func(t *testing.T, release, images string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		stubs := map[string]string{
			"helm": "#!/bin/sh\ncase \"$*\" in *\"-n argo status loop-runtime-build-cwts -o json\"*) printf '{\"info\":{\"status\":\"%s\"}}' \"$FAKE_RELEASE\" ;; *) exit 1 ;; esac\n",
			"kubectl": "#!/bin/sh\ncase \"$*\" in *\"--context build get clusterworkflowtemplate \"*)\n" +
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
		cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "clone-runner-installed-check.sh"),
			"build", filepath.Join(repoRoot(), "infra", "helmfile", "environments", "staging.yaml"), state)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_RELEASE="+release, "FAKE_IMAGES="+images)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := run(t, "deployed", pinned); err != nil {
		t.Fatalf("the check failed with the pinned runner installed: %v\n%s", err, out)
	}
	for name, tc := range map[string]struct{ release, images string }{
		"a release that failed":          {"failed", pinned},
		"a release pending an upgrade":   {"pending-upgrade", pinned},
		"templates with another runner":  {"deployed", "ghcr.io/getloopscale/loopruntime-clone-runner:develop-0000000"},
		"templates with a second runner": {"deployed", pinned + " ghcr.io/getloopscale/loopruntime-clone-runner:develop-0000000"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run(t, tc.release, tc.images)
			if err == nil || !strings.Contains(out, "clone-runner-installed-check") {
				t.Fatalf("the check passed with %s: %v\n%s", name, err, out)
			}
		})
	}
}
