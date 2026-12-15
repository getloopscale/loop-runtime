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

// infra/preprod/images.sh checks the images preprod.yaml pins, as anyone can read them. The
// stand-in oras answers for the references it is given.

const pinnedImageSHA = "0123456789abcdef0123456789abcdef01234567"

func checkPreprodImages(t *testing.T, exist string, pins ...string) (out, summary string, err error) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("oras", `#!/usr/bin/env bash
[[ "$1" == resolve && " $EXIST " == *" ${2#ghcr.io/getloopscale/} "* ]] && echo sha256:aa && exit
echo "Error: $2: not found" >&2
exit 1
`, 0o755)
	environment := "platformImages:\n  tags:\n"
	for _, image := range pins {
		environment += "    " + image + ": \"" + pinnedImageSHA + "\"\n"
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "preprod", "images.sh"))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "EXIST="+exist,
		"PREPROD_ENVIRONMENT_FILE="+write("preprod.yaml", environment, 0o644), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"))
	b, err := cmd.CombinedOutput()
	s, _ := os.ReadFile(filepath.Join(dir, "summary"))
	return string(b), string(s), err
}

func TestPreprodImagesThatArePublicMustExist(t *testing.T) {
	const sandbox = "loopsandbox:sha-0123456 loopsandbox-firecracker:sha-0123456"
	if out, _, err := checkPreprodImages(t, "loopedge:develop-0123456 "+sandbox, "loopedge", "loopsandbox"); err != nil {
		t.Errorf("every image exists: %v\n%s", err, out)
	}
	out, _, err := checkPreprodImages(t, "loopedge:develop-0123456 loopsandbox:sha-0123456", "loopedge", "loopmem", "loopsandbox")
	if err == nil || !strings.Contains(out, "loopmem:develop-0123456") || !strings.Contains(out, "loopsandbox-firecracker:sha-0123456") {
		t.Errorf("err = %v; want a failure that names both missing images:\n%s", err, out)
	}
}

// A private image cannot be read here, and the run says which ones it left out.
func TestPreprodImagesThatArePrivateAreReportedAsNotChecked(t *testing.T) {
	out, summary, err := checkPreprodImages(t, "loopedge:develop-0123456", "loopedge", "looprag", "loopstore")
	if err != nil {
		t.Errorf("a private image is no failure: %v\n%s", err, out)
	}
	for _, image := range []string{"looprag:develop-0123456", "loopstore:develop-0123456"} {
		if !strings.Contains(summary, image) {
			t.Errorf("the summary does not name %s", image)
		}
	}
	if !strings.Contains(out, "::warning") || !strings.Contains(out, "2 private images were not checked") || !strings.Contains(out, "1 public") {
		t.Errorf("the run must count what it checked and what it did not:\n%s", out)
	}
}

// This repository is public: a token that reads the private packages would be in reach of a
// fork's pull request, and its workflow does not ask for one.
func TestPreprodImagesAreCheckedWithoutAToken(t *testing.T) {
	const path = ".github/workflows/preprod-images.yml"
	wf := loadWorkflow(t, path)
	for name, job := range wf.Jobs {
		for _, permission := range []string{"packages", "id-token"} {
			if job.Permissions[permission] != "" {
				t.Errorf("job %s has %s: %s", name, permission, job.Permissions[permission])
			}
		}
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(), path))
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"secrets.", "github.token", "oras login"} {
		if strings.Contains(string(b), token) {
			t.Errorf("the workflow uses %q", token)
		}
	}
}
