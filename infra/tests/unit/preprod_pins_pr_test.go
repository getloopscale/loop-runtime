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

// infra/preprod/pins-pr.sh runs after develop publishes images: it moves preprod's pins to the
// newest builds and keeps one pull request open with the change. Stand-ins for git, gh and
// images.sh record what the script asked of them.

type pinsPRRun struct {
	out, calls string
	err        error
}

// runPinsPR runs pins-pr.sh. behind says whether images.sh moved a pin; openPR is the number gh
// lists for the branch, or "" for none; updateFails makes images.sh fail.
func runPinsPR(t *testing.T, behind bool, openPR string, updateFails bool) pinsPRRun {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("git", `#!/usr/bin/env bash
echo "git $*" >> "$CALLS"
if [[ "$1" == diff && " $* " == *" --quiet "* ]]; then [[ "$BEHIND" == true ]] && exit 1; exit 0; fi
[[ "$1" == diff ]] && echo '+    loopruntime-api: "aaaa"'
exit 0
`)
	write("gh", `#!/usr/bin/env bash
echo "gh $*" >> "$CALLS"
[[ "$1 $2" == "pr list" ]] && echo "$OPEN_PR"
exit 0
`)
	images := write("images.sh", `#!/usr/bin/env bash
echo "images.sh $*" >> "$CALLS"
[[ "$UPDATE_FAILS" == true ]] && { echo "cannot read ghcr.io/getloopscale/loopmem" >&2; exit 1; }
[[ "$BEHIND" == true ]] && echo "preprod-images: loopruntime-api: pinned aaaa in place of 0123456" >&2
exit 0
`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "preprod", "pins-pr.sh"))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls,
		"PREPROD_IMAGES_SCRIPT="+images, "OPEN_PR="+openPR,
		"BEHIND="+map[bool]string{true: "true", false: "false"}[behind],
		"UPDATE_FAILS="+map[bool]string{true: "true", false: "false"}[updateFails])
	out, err := cmd.CombinedOutput()
	c, _ := os.ReadFile(calls)
	return pinsPRRun{string(out), string(c), err}
}

func TestPinsPROpensAPullRequestWhenAPinIsBehind(t *testing.T) {
	r := runPinsPR(t, true, "", false)
	if r.err != nil {
		t.Fatalf("pins-pr.sh: %v\n%s", r.err, r.out)
	}
	for _, want := range []string{"images.sh --update", "push --force origin HEAD:refs/heads/preprod-image-pins", "gh pr create --base develop --head preprod-image-pins"} {
		if !strings.Contains(r.calls, want) {
			t.Errorf("no %q among the calls:\n%s", want, r.calls)
		}
	}
}

// One pull request at a time: a newer publish rebuilds the branch, and the open pull request
// follows it.
func TestPinsPRUpdatesTheOpenPullRequestInsteadOfOpeningAnother(t *testing.T) {
	r := runPinsPR(t, true, "12", false)
	if r.err != nil {
		t.Fatalf("pins-pr.sh: %v\n%s", r.err, r.out)
	}
	if !strings.Contains(r.calls, "push --force origin HEAD:refs/heads/preprod-image-pins") {
		t.Errorf("the branch was not pushed:\n%s", r.calls)
	}
	if strings.Contains(r.calls, "pr create") {
		t.Errorf("a second pull request was opened:\n%s", r.calls)
	}
	if !strings.Contains(r.out, "#12") {
		t.Errorf("the run does not name the pull request it updated:\n%s", r.out)
	}
}

func TestPinsPRChangesNothingWhenNoPinIsBehind(t *testing.T) {
	r := runPinsPR(t, false, "", false)
	if r.err != nil {
		t.Fatalf("pins-pr.sh: %v\n%s", r.err, r.out)
	}
	if strings.Contains(r.calls, "push") || strings.Contains(r.calls, "pr create") || strings.Contains(r.calls, "pr close") {
		t.Errorf("nothing was behind, yet it pushed or changed a pull request:\n%s", r.calls)
	}
}

// A pull request left open by an earlier run moves pins that develop already has (#690 repeated
// #695): with nothing behind, the run closes it and deletes its branch.
func TestPinsPRClosesTheOpenPullRequestWhenNoPinIsBehind(t *testing.T) {
	r := runPinsPR(t, false, "12", false)
	if r.err != nil {
		t.Fatalf("pins-pr.sh: %v\n%s", r.err, r.out)
	}
	if !strings.Contains(r.calls, "gh pr close 12") || !strings.Contains(r.calls, "--delete-branch") {
		t.Errorf("the open pull request was not closed with its branch:\n%s", r.calls)
	}
	if strings.Contains(r.calls, "push") || strings.Contains(r.calls, "pr create") {
		t.Errorf("nothing was behind, yet it pushed or opened a pull request:\n%s", r.calls)
	}
	if !strings.Contains(r.out, "#12") {
		t.Errorf("the run does not name the pull request it closed:\n%s", r.out)
	}
}

func TestPinsPRFailsWithoutPushingWhenAnImageCannotBeRead(t *testing.T) {
	r := runPinsPR(t, true, "", true)
	if r.err == nil {
		t.Errorf("images.sh failed and pins-pr.sh did not:\n%s", r.out)
	}
	if strings.Contains(r.calls, "push") || strings.Contains(r.calls, "pr create") {
		t.Errorf("it pushed after images.sh failed:\n%s", r.calls)
	}
}
