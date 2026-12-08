// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The Dockerfile says what an image is; the build says when and from what it was built.
//
// docker/metadata-action derives org.opencontainers.image.title, .description and .licenses
// from the repository's metadata, and a --label passed to the build overrides the LABEL a
// Dockerfile sets. On the forge those three come out empty, so loopguardrails 0.20.0 shipped
// with an empty license label although its Dockerfile says LicenseRef-Proprietary
// (getloopscale/loop-guardrails#91). On GitHub the license comes from LICENSE detection,
// which reads a proprietary license as NOASSERTION.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The labels a Dockerfile owns, which the build must not override.
var dockerfileOwnedLabels = []string{
	"org.opencontainers.image.title",
	"org.opencontainers.image.description",
	"org.opencontainers.image.licenses",
}

func TestBuildPublishPassesTheFilteredLabelsToTheBuild(t *testing.T) {
	build := stepByID(t, buildPublishSteps(t), "build")
	if got := strings.TrimSpace(build.With["labels"]); got != "${{ steps.labels.outputs.labels }}" {
		t.Fatalf("the build step passes labels %q; want the filtered `steps.labels.outputs.labels`, so the Dockerfile keeps title, description and licenses", got)
	}
}

// runLabelsStep runs the `labels` step's script on the labels metadata-action produced and
// returns the labels it hands to the build.
func runLabelsStep(t *testing.T, metaLabels string) []string {
	t.Helper()
	step := stepByID(t, buildPublishSteps(t), "labels")
	out := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+out, "META_LABELS="+metaLabels)
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("labels script failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("labels step wrote no outputs: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "labels<<") || lines[len(lines)-1] != strings.TrimPrefix(lines[0], "labels<<") {
		t.Fatalf("labels step must write a multiline `labels` output; wrote:\n%s", data)
	}
	return lines[1 : len(lines)-1]
}

func TestBuildPublishLeavesTheIdentityLabelsToTheDockerfile(t *testing.T) {
	meta := strings.Join([]string{
		"org.opencontainers.image.created=2026-12-08T18:08:18.919Z",
		"org.opencontainers.image.description=",
		"org.opencontainers.image.licenses=",
		"org.opencontainers.image.revision=cef5f16018bb4a94d70dfcd7246ca63554e208f9",
		"org.opencontainers.image.source=https://git.getloopscale.com/getloopscale/loop-guardrails",
		"org.opencontainers.image.title=loop-guardrails",
		"org.opencontainers.image.url=https://git.getloopscale.com/getloopscale/loop-guardrails",
		"org.opencontainers.image.version=0.20.0",
	}, "\n")

	got := runLabelsStep(t, meta)

	want := []string{
		"org.opencontainers.image.created=2026-12-08T18:08:18.919Z",
		"org.opencontainers.image.revision=cef5f16018bb4a94d70dfcd7246ca63554e208f9",
		"org.opencontainers.image.source=https://git.getloopscale.com/getloopscale/loop-guardrails",
		"org.opencontainers.image.url=https://git.getloopscale.com/getloopscale/loop-guardrails",
		"org.opencontainers.image.version=0.20.0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("labels handed to the build:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, label := range got {
		for _, owned := range dockerfileOwnedLabels {
			if strings.HasPrefix(label, owned+"=") {
				t.Fatalf("the build overrides %s, which the Dockerfile owns", owned)
			}
		}
	}
}

func TestBuildPublishLabelsStepAcceptsOnlyDockerfileOwnedLabels(t *testing.T) {
	got := runLabelsStep(t, "org.opencontainers.image.title=x\norg.opencontainers.image.licenses=")
	if len(got) != 0 {
		t.Fatalf("with only Dockerfile-owned labels the build gets none; got %q", got)
	}
}
