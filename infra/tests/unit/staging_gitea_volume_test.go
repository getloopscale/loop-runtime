// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// infra/staging/gitea-volume.sh prepares staging's core cluster for Gitea's EBS volume: the
// snapshot controller, which EKS has as an add-on, and the class of the claim that exists.

// giteaVolume runs the script with a kubectl that answers with the claim's class and the
// controller's image, and records what it applies.
func giteaVolume(t *testing.T, verb, claimClass, controllerImage string, kubectlExit string) (stdout, applied string, err error) {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "applied")
	kubectl := `#!/usr/bin/env bash
case "$*" in
  *"get pvc"*) printf '%s' "` + claimClass + `"; exit ` + kubectlExit + ` ;;
  *"get deployment snapshot-controller"*) printf '%s' "` + controllerImage + `" ;;
  *apply*) echo "$*" >>"` + record + `" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/gitea-volume.sh"), verb, "core")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	var errs strings.Builder
	cmd.Stderr = &errs
	out, err := cmd.Output()
	t.Logf("gitea-volume.sh %s: %s%s", verb, out, errs.String())
	raw, _ := os.ReadFile(record)
	return strings.TrimSpace(string(out)), string(raw), err
}

func TestADeployKeepsTheClassOfGiteasClaim(t *testing.T) {
	if got, _, err := giteaVolume(t, "claim-class", "standard", "", "0"); err != nil || got != "standard" {
		t.Errorf("class %q, %v", got, err)
	}
	// A cluster just built has no claim: the environment's class applies.
	if got, _, err := giteaVolume(t, "claim-class", "", "", "0"); err != nil || got != "" {
		t.Errorf("class %q, %v", got, err)
	}
	// Taking "the cluster did not answer" for "no claim" would ask for a change of class.
	if _, _, err := giteaVolume(t, "claim-class", "", "", "1"); err == nil {
		t.Error("a claim that could not be read passed for one that does not exist")
	}
}

func TestTheSnapshotControllerIsInstalledOnce(t *testing.T) {
	_, applied, err := giteaVolume(t, "snapshot-controller", "", "", "0")
	if err != nil {
		t.Fatal(err)
	}
	// The controller exits when a kind it watches does not exist.
	crd, controller := strings.Index(applied, "volumesnapshotcontents"), strings.Index(applied, "setup-snapshot-controller")
	if crd < 0 || controller < crd {
		t.Errorf("applied:\n%s", applied)
	}
	if _, again, err := giteaVolume(t, "snapshot-controller", "", "registry.k8s.io/sig-storage/snapshot-controller:v8.7.1", "0"); err != nil || again != "" {
		t.Errorf("an installed controller was applied again: %q, %v", again, err)
	}
}
