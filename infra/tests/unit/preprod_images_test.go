// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// infra/preprod/images.sh checks the images preprod.yaml pins, as anyone can read them. The
// stand-in oras answers for the references it is given.

const (
	pinnedImageSHA = "0123456789abcdef0123456789abcdef01234567"
	newestCommit   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	unbuiltCommit  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	olderCommit    = "cccccccccccccccccccccccccccccccccccccccc"
)

func checkPreprodImages(t *testing.T, exist string, pins ...string) (out, summary string, err error) {
	t.Helper()
	out, summary, _, err = runPreprodImages(t, nil, exist, pins...)
	return out, summary, err
}

// runPreprodImages runs images.sh with args and returns, besides its output, the environment file
// as the script left it.
func runPreprodImages(t *testing.T, args []string, exist string, pins ...string) (out, summary, environment string, err error) {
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
if [[ "$1 $2" == "repo tags" ]]; then
  for ref in $EXIST; do [[ "${ref%%:*}" == "${3#ghcr.io/getloopscale/}" ]] && echo "${ref#*:}"; done
  exit 0
fi
echo "Error: $2: not found" >&2
exit 1
`, 0o755)
	// develop's own commits, the newest first. The pinned one is the third.
	// CHANGED is what changed since the pinned commit, as git diff --name-only lists it.
	write("git", `#!/usr/bin/env bash
if [[ "$1" == diff ]]; then
  shift; while [[ "$1" != -- ]]; do shift; done; shift
  for file in $CHANGED; do for spec in "$@"; do [[ "$file" == ${spec#:(glob)} ]] && echo "$file" && break; done; done
  exit
fi
printf '%s\n' `+newestCommit+" "+unbuiltCommit+" "+pinnedImageSHA+" "+olderCommit+"\n", 0o755)
	content := "# pins\nplatformImages:\n  tags:\n"
	for _, image := range pins {
		content += "    " + image + ": \"" + pinnedImageSHA + "\"\n"
	}
	file := write("preprod.yaml", content, 0o644)
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "preprod", "images.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "EXIST="+exist,
		"PREPROD_ENVIRONMENT_FILE="+file, "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"))
	b, err := cmd.CombinedOutput()
	s, _ := os.ReadFile(filepath.Join(dir, "summary"))
	e, _ := os.ReadFile(file)
	return string(b), string(s), string(e), err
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

// deploy.sh moves staging to the newest build of every image of this repository, and the pins of
// preprod move by hand: the API of preprod was eight merges behind the one staging had tested.
func TestPreprodImagesOfThisRepositoryAreTheNewestBuilds(t *testing.T) {
	t.Setenv("CHANGED", "api/server.go")
	const pinned = "loopruntime-api:develop-0123456 loopruntime-api:develop-ccccccc"
	if out, _, err := checkPreprodImages(t, pinned, "loopruntime-api"); err != nil {
		t.Errorf("no commit after the pinned one has a build: %v\n%s", err, out)
	}
	out, _, err := checkPreprodImages(t, pinned+" loopruntime-api:develop-aaaaaaa", "loopruntime-api")
	if err == nil || !strings.Contains(out, "loopruntime-api is pinned to 0123456") || !strings.Contains(out, newestCommit) {
		t.Errorf("err = %v; want a failure that names the image and the commit to pin:\n%s", err, out)
	}
}

// Pins aged unnoticed until a round found the API behind a CVE fix. With --update, images.sh moves
// each pin that is behind to the newest build and leaves the rest of the file as it was.
func TestPreprodImagesUpdateMovesEachPinBehindToTheNewestBuild(t *testing.T) {
	t.Setenv("CHANGED", "api/server.go")
	const builds = "loopruntime-api:develop-0123456 loopruntime-api:develop-aaaaaaa loopedge:develop-0123456"
	out, _, environment, err := runPreprodImages(t, []string{"--update"}, builds, "loopruntime-api", "loopedge")
	if err != nil {
		t.Fatalf("an update must succeed: %v\n%s", err, out)
	}
	want := "# pins\nplatformImages:\n  tags:\n    loopruntime-api: \"" + newestCommit + "\"\n    loopedge: \"" + pinnedImageSHA + "\"\n"
	if environment != want {
		t.Errorf("environment after --update:\n%s\nwant:\n%s\noutput:\n%s", environment, want, out)
	}
	if out, _, err := checkPreprodImages(t, builds, "loopruntime-api"); err == nil {
		t.Errorf("without --update a pin behind still fails the check:\n%s", out)
	}
}

// An update cannot pin what does not exist, so a missing image still fails it.
func TestPreprodImagesUpdateStillFailsOnAMissingImage(t *testing.T) {
	out, _, environment, err := runPreprodImages(t, []string{"--update"}, "loopedge:develop-0123456", "loopedge", "loopmem")
	if err == nil || !strings.Contains(out, "loopmem:develop-0123456") {
		t.Errorf("err = %v; want a failure that names loopmem:\n%s", err, out)
	}
	if strings.Contains(environment, newestCommit) {
		t.Errorf("nothing was behind, yet the file changed:\n%s", environment)
	}
}

// Every push to develop may publish an image again from the same sources, as the merge of a pins
// change did. A build whose sources did not change since the pinned commit is no newer image.
func TestPreprodImagesRebuiltFromTheSameSourcesAreNotNewer(t *testing.T) {
	t.Setenv("CHANGED", "infra/helmfile/environments/preprod.yaml")
	const builds = "loopruntime-api:develop-0123456 loopruntime-api:develop-aaaaaaa"
	if out, _, err := checkPreprodImages(t, builds, "loopruntime-api"); err != nil {
		t.Errorf("the newer build has the pinned sources: %v\n%s", err, out)
	}
}

// The images other repositories build move on staging only when their pin moves in git, so both
// environments can be compared here. Staging's tags hold the first seven characters of the commit.
// LoopSandbox is left out: preprod runs its firecracker driver, whose files staging's build, made
// for the container driver, was published without. images.sh checks that both images exist.
func TestPreprodPinsTheExternalImagesStagingRuns(t *testing.T) {
	pins := func(environment string) map[string]string {
		var env struct {
			PlatformImages struct {
				Tags map[string]string `yaml:"tags"`
			} `yaml:"platformImages"`
		}
		if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", environment+".yaml")), &env); err != nil {
			t.Fatalf("parse %s.yaml: %v", environment, err)
		}
		return env.PlatformImages.Tags
	}
	list := regexp.MustCompile(`(?m)^EXTERNAL_IMAGES="([^"]+)"`).FindStringSubmatch(readRepoFile(t, "infra", "staging", "deploy.sh"))
	if list == nil {
		t.Fatal("deploy.sh has no EXTERNAL_IMAGES=\"...\" line")
	}
	staging, preprod := pins("staging"), pins("preprod")
	for _, image := range strings.Fields(list[1]) {
		if image == "loopsandbox" {
			continue
		}
		// A staging pin may name the build's digest too (develop-<sha7>@sha256:...): the
		// commit is the part between "develop-" and "@".
		tag, _, _ := strings.Cut(staging[image], "@")
		_, commit, _ := strings.Cut(tag, "-")
		if commit == "" || !strings.HasPrefix(preprod[image], commit) {
			t.Errorf("%s: preprod pins %q and staging runs %q: pin the same commit in both", image, preprod[image], staging[image])
		}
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

// On a pull request, a pin is held to being the newest build only when the pull request moves it.
// A pull request that changed one line of preprod.yaml went red each time develop published new
// builds of images it never touched (#739). PREPROD_PINS_BASE_FILE is preprod.yaml as the base
// branch has it.
func TestPreprodImagesHoldAPullRequestToThePinsItMoves(t *testing.T) {
	t.Setenv("CHANGED", "api/server.go")
	const builds = "loopruntime-api:develop-0123456 loopruntime-api:develop-aaaaaaa"
	base := filepath.Join(t.TempDir(), "base-preprod.yaml")

	if err := os.WriteFile(base, []byte("platformImages:\n  tags:\n    loopruntime-api: \""+pinnedImageSHA+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PREPROD_PINS_BASE_FILE", base)
	if out, _, err := checkPreprodImages(t, builds, "loopruntime-api"); err != nil {
		t.Errorf("the pull request did not move the api pin, so a newer build of it is not its concern: %v\n%s", err, out)
	}
	if out, _, err := checkPreprodImages(t, "loopruntime-api:develop-aaaaaaa", "loopruntime-api"); err == nil || !strings.Contains(out, "loopruntime-api:develop-0123456") {
		t.Errorf("err = %v; a pin the pull request did not move must still exist:\n%s", err, out)
	}

	if err := os.WriteFile(base, []byte("platformImages:\n  tags:\n    loopruntime-api: \""+olderCommit+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := checkPreprodImages(t, builds, "loopruntime-api")
	if err == nil || !strings.Contains(out, "loopruntime-api is pinned to 0123456") {
		t.Errorf("err = %v; the pull request moved the api pin to a build that is not the newest, and must fail:\n%s", err, out)
	}
}
