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

// infra/preprod/images.sh puts the images preprod.yaml pins in ECR. The stand-in oras keeps
// each registry as files, <reference> holding the digest. ECR's tags are immutable and a tag is
// the full commit SHA; GHCR's carry seven characters of it.

const (
	preprodECR     = "697741969364.dkr.ecr.us-east-1.amazonaws.com"
	pinnedImageSHA = "0123456789abcdef0123456789abcdef01234567"
)

func runPreprodImages(t *testing.T, world, pins string, args ...string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	stub := `#!/usr/bin/env bash
file() { printf '%s/%s' "$WORLD" "$(tr '/:@' '___' <<<"$1")"; }
echo "oras $*" >> "$WORLD/calls"
case "$1" in
  resolve) cat "$(file "$2")" 2>/dev/null || { echo "Error: $2: not found" >&2; exit 1; } ;;
  cp)
    [[ "$2" == -r ]] || { echo "the copy leaves the signatures behind" >&2; exit 2; }
    case "$3" in *@*) digest="${3#*@}" ;; *) digest="$(cat "$(file "$3")")" ;; esac
    printf '%s' "$digest" > "$(file "$4")" ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "oras"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	environment := filepath.Join(t.TempDir(), "preprod.yaml")
	content := "platformImages:\n  registry: \"" + preprodECR + "/\"\n  tags:\n" + pins
	if err := os.WriteFile(environment, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "preprod", "images.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "WORLD="+world, "PREPROD_ENVIRONMENT_FILE="+environment)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func putImage(t *testing.T, world, reference, digest string) {
	t.Helper()
	name := strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(reference)
	if err := os.WriteFile(filepath.Join(world, name), []byte(digest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func imageAt(world, reference string) string {
	b, _ := os.ReadFile(filepath.Join(world, strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(reference)))
	return string(b)
}

func TestPreprodImagesAreCopiedToECRUnderTheirFullCommit(t *testing.T) {
	world := t.TempDir()
	pins := "    loopruntime-api: \"" + pinnedImageSHA + "\"\n    loopsandbox: \"" + pinnedImageSHA + "\"\n"
	for image, digest := range map[string]string{
		"loopruntime-api:develop-0123456":     "sha256:aa",
		"loopsandbox:sha-0123456":             "sha256:bb",
		"loopsandbox-firecracker:sha-0123456": "sha256:cc",
	} {
		putImage(t, world, "ghcr.io/getloopscale/"+image, digest)
	}
	// loop-sandbox's signature is a tag of its own.
	putImage(t, world, "ghcr.io/getloopscale/loopsandbox:sha256-bb.sig", "sha256:signature")
	for run := 1; run <= 2; run++ {
		if out, err := runPreprodImages(t, world, pins, "copy"); err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, out)
		}
	}
	for image, want := range map[string]string{"loopruntime-api": "sha256:aa", "loopsandbox": "sha256:bb", "loopsandbox-firecracker": "sha256:cc"} {
		if got := imageAt(world, preprodECR+"/"+image+":"+pinnedImageSHA); got != want {
			t.Errorf("%s in ECR = %q, want %s", image, got, want)
		}
	}
	if got := imageAt(world, preprodECR+"/loopsandbox:sha256-bb.sig"); got != "sha256:signature" {
		t.Errorf("the signature in ECR = %q: it stayed behind", got)
	}
	calls, _ := os.ReadFile(filepath.Join(world, "calls"))
	if n := strings.Count(string(calls), "oras cp"); n != 4 {
		t.Errorf("%d copies in two runs, want 4: the second run has nothing to do", n)
	}
}

func TestPreprodImagesCopyNothingWhenAPinHasNoImage(t *testing.T) {
	world := t.TempDir()
	pins := "    loopedge: \"" + pinnedImageSHA + "\"\n    loopmem: \"" + pinnedImageSHA + "\"\n    looprag: \"" + pinnedImageSHA + "\"\n"
	putImage(t, world, "ghcr.io/getloopscale/loopedge:develop-0123456", "sha256:aa")
	for _, mode := range []string{"check", "copy"} {
		out, err := runPreprodImages(t, world, pins, mode)
		if err == nil || !strings.Contains(out, "loopmem:develop-0123456") || !strings.Contains(out, "looprag:develop-0123456") {
			t.Errorf("%s: err = %v; want a refusal that names both missing images:\n%s", mode, err, out)
		}
	}
	if imageAt(world, preprodECR+"/loopedge:"+pinnedImageSHA) != "" {
		t.Error("an image was copied although others are missing")
	}
}

func TestPreprodImagesRefuseAnotherImageUnderTheSameTag(t *testing.T) {
	world := t.TempDir()
	putImage(t, world, "ghcr.io/getloopscale/loopedge:develop-0123456", "sha256:aa")
	putImage(t, world, preprodECR+"/loopedge:"+pinnedImageSHA, "sha256:other")
	out, err := runPreprodImages(t, world, "    loopedge: \""+pinnedImageSHA+"\"\n", "copy")
	if err == nil || !strings.Contains(out, "sha256:other") {
		t.Errorf("err = %v; want a refusal that names what ECR holds:\n%s", err, out)
	}
}

// The role ECR trusts accepts the develop and main pushes of this repository only, and a
// pull request must not reach it.
func TestPreprodImagesAreCopiedFromDevelopOnly(t *testing.T) {
	wf := loadWorkflow(t, ".github/workflows/preprod-images.yml")
	for name, job := range wf.Jobs {
		if job.Permissions["id-token"] == "write" && !strings.Contains(job.If, "github.ref == 'refs/heads/develop'") {
			t.Errorf("job %s can assume an AWS role and runs outside develop (if: %q)", name, job.If)
		}
	}
	if wf.Jobs["copy"].Permissions["id-token"] != "write" {
		t.Error("the copy job cannot assume the publish role")
	}
}
