// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// toolDownloads is the directory every CI step that runs install-tools.sh keeps its checked
// downloads in (INSTALL_TOOLS_DOWNLOADS), restored from the Actions cache under toolDownloadsKey.
const toolDownloads = "${{ runner.temp }}/tool-downloads"

// toolDownloadsKey is the one key of the kept downloads, shared by every job: the hash of every
// pin infra/tools/fetch-downloads.sh fills the directory from.
const toolDownloadsKey = "tool-downloads-${{ runner.os }}-${{ runner.arch }}-${{ hashFiles('**/infra/tools/tools.lock', '**/infra/tools/test-tools.lock', '**/infra/tests/kind/operator-apply/kubectl.lock', '**/infra/images/heavy-job/Dockerfile') }}"

// A job that downloads a pinned tool on every run fails with the release host: on run
// 52437839477 github.com answered 502 four times for yq, and the operator-kind job of #1880
// went red with nothing wrong in the change (#1883). Every step that runs install-tools.sh
// keeps its downloads in toolDownloads, restored right before it under the shared key, so a
// job whose locks did not change installs without the network. No such job saves the entry:
// one per job would put about ten entries in a cache whose 10 GB also hold the Go caches.
func TestEveryJobThatInstallsToolsRestoresTheSharedDownloads(t *testing.T) {
	var installs int
	for where, steps := range usesSteps(t) {
		for i, step := range steps {
			if !strings.Contains(step.Run, "install-tools.sh") {
				continue
			}
			installs++
			if got := step.Env["INSTALL_TOOLS_DOWNLOADS"]; got != toolDownloads {
				t.Errorf("%s, step %q: INSTALL_TOOLS_DOWNLOADS is %q, want %q", where, step.Name, got, toolDownloads)
			}
			restore := cacheStep(steps[:i], "actions/cache/restore@", true)
			if restore == nil {
				t.Errorf("%s, step %q: no actions/cache/restore of %s comes right before it", where, step.Name, toolDownloads)
				continue
			}
			if key := restore.With["key"]; key != toolDownloadsKey {
				t.Errorf("%s, step %q: the restore's key is %v, want the shared %s", where, restore.Name, key, toolDownloadsKey)
			}
			if restore.If != step.If {
				t.Errorf("%s, step %q: the restore runs on %q and the install on %q", where, restore.Name, restore.If, step.If)
			}
		}
	}
	if installs == 0 {
		t.Fatal("no step runs install-tools.sh: this test checks nothing")
	}
}

// Two jobs save the kept downloads, after they filled them with fetch-downloads.sh: ci.yml's
// tool-downloads on a push to develop or main, and cache-warm.yml's on main's ref, where a
// merge group reads it. A pull request reads its base branch's entry, so the cache holds one
// entry per pin hash and branch (#1883).
func TestOnlyCIsPushAndTheWarmerSaveTheToolDownloads(t *testing.T) {
	var saves []string
	workflows, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range workflows {
		workflow := filepath.Base(file)
		for name, job := range ciJobs(t, workflow) {
			fetched := false
			for _, step := range job.Steps {
				fetched = fetched || strings.Contains(step.Run, "infra/tools/fetch-downloads.sh")
				if !strings.HasPrefix(step.Uses, "actions/cache/save@") || step.With["path"] != toolDownloads {
					continue
				}
				where := workflow + " job " + name
				saves = append(saves, where)
				if where != "ci.yml job tool-downloads" && where != "cache-warm.yml job tool-downloads" {
					t.Errorf("%s, step %q, saves %s: only the tool-downloads jobs of ci.yml and cache-warm.yml do", where, step.Name, toolDownloads)
				}
				if step.With["key"] != toolDownloadsKey {
					t.Errorf("%s, step %q, saves under %v, want the shared %s", where, step.Name, step.With["key"], toolDownloadsKey)
				}
				if workflow == "ci.yml" && !strings.Contains(step.If, "github.event_name == 'push'") {
					t.Errorf("%s, step %q, saves on if %q, not only on a push", where, step.Name, step.If)
				}
				if !fetched {
					t.Errorf("%s, step %q, saves %s without running infra/tools/fetch-downloads.sh first", where, step.Name, toolDownloads)
				}
			}
		}
	}
	if len(saves) != 2 {
		t.Errorf("%s is saved by %d jobs (%v), want the tool-downloads jobs of ci.yml and cache-warm.yml", toolDownloads, len(saves), saves)
	}
}

// fetch-downloads.sh fills the entry from every file its key hashes, so no job that restores
// it finds a tool missing and downloads it.
func TestTheToolDownloadsComeFromEveryFileTheirKeyHashes(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "fetch-downloads.sh")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	hashed := regexp.MustCompile(`'\*\*/([^']+)'`).FindAllStringSubmatch(toolDownloadsKey, -1)
	if len(hashed) == 0 {
		t.Fatal("the key of the tool downloads hashes no file: this test checks nothing")
	}
	for _, file := range hashed {
		dir, base := filepath.Split(file[1])
		named := "$repo/" + file[1]
		if dir == "infra/tools/" {
			named = "$here/" + base
		}
		if !strings.Contains(string(script), named) {
			t.Errorf("infra/tools/fetch-downloads.sh reads nothing from %s, which the key of the tool downloads hashes", file[1])
		}
	}
}

// cacheStep returns the step next to the install, the last of steps when before is true or the
// first otherwise, if it uses the given cache action on toolDownloads.
func cacheStep(steps []ciStep, uses string, before bool) *ciStep {
	if len(steps) == 0 {
		return nil
	}
	s := steps[0]
	if before {
		s = steps[len(steps)-1]
	}
	if !strings.HasPrefix(s.Uses, uses) || s.With["path"] != toolDownloads {
		return nil
	}
	return &s
}

// A step that runs install-envtest.sh either never downloads (ENVTEST_DOWNLOAD=never, the
// archive the envtest-cache job handed over) or reads the archive from the Actions cache first:
// on run 52463930281 the release host answered 502 for the envtest archive (#1883).
func TestEveryEnvtestInstallReadsACachedArchive(t *testing.T) {
	var installs int
	for where, steps := range usesSteps(t) {
		for i, step := range steps {
			if !strings.Contains(step.Run, "install-envtest.sh") {
				continue
			}
			installs++
			if step.Env["ENVTEST_DOWNLOAD"] == "never" {
				continue
			}
			restored := false
			for _, before := range steps[:i] {
				path, _ := before.With["path"].(string)
				restored = restored || (strings.HasPrefix(before.Uses, "actions/cache/restore@") && strings.Contains(path, "envtest"))
			}
			if !restored {
				t.Errorf("%s, step %q, may download the envtest archive and restores none from the Actions cache before it", where, step.Name)
			}
		}
	}
	if installs == 0 {
		t.Fatal("no step runs install-envtest.sh: this test checks nothing")
	}
}

// toolDownloadsContext is the build context the images that install pinned tools read their
// kept downloads from, and toolDownloadsMount the mount of it in their RUN.
const (
	toolDownloadsContext = `--build-context tool-downloads="${RUNNER_TEMP}/tool-downloads"`
	toolDownloadsMount   = "--mount=type=bind,from=tool-downloads,target=/tmp/tool-downloads"
)

var installerCall = regexp.MustCompile(`install-tools\.sh|install-envtest\.sh|heavy-job/tools\.sh|/tmp/tools/tools\.sh`)

// toolImages returns the Dockerfiles of the repository that run an installer of infra/tools, and checks
// that each mounts the kept downloads where it runs one.
func toolImages(t *testing.T) map[string]bool {
	t.Helper()
	var dockerfiles []string
	err := filepath.WalkDir(repoRoot(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(d.Name(), "Dockerfile") {
			rel, err := filepath.Rel(repoRoot(), path)
			if err != nil {
				return err
			}
			dockerfiles = append(dockerfiles, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("list the Dockerfiles: %v", err)
	}
	images := map[string]bool{}
	for _, rel := range dockerfiles {
		data, err := os.ReadFile(filepath.Join(repoRoot(), rel)) //nolint:gosec // G304: a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		// Comment lines go first, as Docker drops them inside a RUN's continued lines, then
		// the continued lines join into one instruction.
		var kept []string
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") {
				kept = append(kept, line)
			}
		}
		text := strings.ReplaceAll(strings.Join(kept, "\n"), "\\\n", " ")
		var runs []string
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "RUN ") && installerCall.MatchString(line) {
				runs = append(runs, line)
			}
		}
		if len(runs) == 0 {
			continue
		}
		images[rel] = true
		if !regexp.MustCompile(`(?m)^FROM scratch AS tool-downloads$`).MatchString(string(data)) {
			t.Errorf("%s runs an installer of infra/tools and has no empty stage tool-downloads for the build to replace with its kept downloads", rel)
		}
		for _, run := range runs {
			if !strings.Contains(run, toolDownloadsMount) || !strings.Contains(run, "INSTALL_TOOLS_DOWNLOADS=/tmp/tool-downloads") {
				t.Errorf("%s runs an installer without the kept downloads (%s and INSTALL_TOOLS_DOWNLOADS=/tmp/tool-downloads): %s", rel, toolDownloadsMount, strings.TrimSpace(run))
			}
		}
	}
	if len(images) == 0 {
		t.Fatal("no Dockerfile runs an installer of infra/tools: this test checks nothing")
	}
	return images
}

// An image that installs pinned tools reads the kept downloads from the Actions cache, wherever
// CI builds it: the step that builds it hands it the directory restored under the shared key,
// and build-publish.yml does the same for a caller that sets tool_downloads (#1883).
func TestEveryBuildOfAnImageThatInstallsToolsReadsTheKeptDownloads(t *testing.T) {
	images := toolImages(t)
	builds := 0
	workflows, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range workflows {
		workflow := filepath.Base(file)
		for name, job := range ciJobs(t, workflow) {
			where := workflow + " job " + name
			if strings.HasSuffix(job.Uses, "/build-publish.yml") {
				if dockerfile, _ := job.With["dockerfile"].(string); images[dockerfile] {
					builds++
					if on, _ := job.With["tool_downloads"].(string); on != "true" && on != "${{ 'true' }}" {
						t.Errorf("%s publishes %s without tool_downloads set to true", where, dockerfile)
					}
				}
			}
			for i, step := range job.Steps {
				built := ""
				for image := range images {
					if strings.Contains(step.Run, "docker build") && strings.Contains(step.Run, "-f "+image) {
						built = image
					}
				}
				if built == "" {
					continue
				}
				builds++
				if !strings.Contains(step.Run, toolDownloadsContext) {
					t.Errorf("%s, step %q, builds %s without %s", where, step.Name, built, toolDownloadsContext)
				}
				restoredBefore(t, where+", step "+step.Name, job.Steps[:i])
			}
		}
	}
	if builds == 0 {
		t.Fatal("no workflow builds an image that installs tools: this test checks nothing")
	}

	publish := ciJobs(t, "build-publish.yml")
	for name, job := range publish {
		first := -1
		for i, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, "docker/build-push-action@") {
				continue
			}
			if first < 0 {
				first = i
			}
			if contexts, _ := step.With["build-contexts"].(string); !strings.Contains(contexts, "tool-downloads=") {
				t.Errorf("build-publish.yml job %s, step %q, builds without the tool-downloads context", name, step.Name)
			}
		}
		if first >= 0 {
			restoredBefore(t, "build-publish.yml job "+name, job.Steps[:first])
		}
	}
}

// restoredBefore fails unless steps restore the kept downloads under the shared key.
func restoredBefore(t *testing.T, where string, steps []ciStep) {
	t.Helper()
	for _, s := range steps {
		if strings.HasPrefix(s.Uses, "actions/cache/restore@") && s.With["path"] == toolDownloads {
			if s.With["key"] != toolDownloadsKey {
				t.Errorf("%s: the restore of %s has key %v, want the shared %s", where, toolDownloads, s.With["key"], toolDownloadsKey)
			}
			return
		}
	}
	t.Errorf("%s: no restore of %s comes before the build", where, toolDownloads)
}
