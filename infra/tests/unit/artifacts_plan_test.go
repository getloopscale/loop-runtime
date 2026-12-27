// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A push to develop builds the images that changed since the last green develop run
// (.github/scripts/artifacts_plan.py). These tests run the script over a scratch repository with
// the live matrix and filters of release-artifacts.yml.

package unit

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type artifactsRepo struct {
	t   *testing.T
	dir string
}

func newArtifactsRepo(t *testing.T, workflow string) *artifactsRepo {
	t.Helper()
	r := &artifactsRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "develop")
	r.commit(map[string]string{releaseArtifactsWorkflow: workflow, "README": "start"})
	return r
}

func (r *artifactsRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes the files and returns the new commit.
func (r *artifactsRepo) commit(files map[string]string) string {
	r.t.Helper()
	for name, content := range files {
		path := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "change")
	return r.git("rev-parse", "HEAD")
}

// selectSince runs the script at HEAD against base and returns the images and the chart switch.
func (r *artifactsRepo) selectSince(base string) ([]string, string) {
	r.t.Helper()
	plan := loadReleaseArtifactsPlan(r.t)
	_, filters := planStepByID(r.t, plan, "set")
	all, err := json.Marshal(planMatrix(r.t, plan))
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(repoRoot(), ".github", "scripts", "artifacts_plan.py"), "select")
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "ALL="+string(all), "FILTERS="+filters, "BASE="+base)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		_ = errors.As(err, &exitErr)
		stderr := ""
		if exitErr != nil {
			stderr = string(exitErr.Stderr)
		}
		r.t.Fatalf("artifacts_plan.py select: %v\n%s", err, stderr)
	}
	var images []string
	charts := ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "images":
			var chosen []plannedImage
			if err := json.Unmarshal([]byte(value), &chosen); err != nil {
				r.t.Fatalf("images is not a JSON matrix: %q", value)
			}
			for _, img := range chosen {
				images = append(images, img.Image)
			}
		case "charts":
			charts = value
		}
	}
	sort.Strings(images)
	return images, charts
}

func liveWorkflow(t *testing.T) string {
	return readRepoFile(t, ".github", "workflows", "release-artifacts.yml")
}

func everyImage(t *testing.T) []string {
	var names []string
	for _, img := range planMatrix(t, loadReleaseArtifactsPlan(t)) {
		names = append(names, img.Image)
	}
	sort.Strings(names)
	return names
}

func expectImages(t *testing.T, got []string, charts string, want []string, wantCharts string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, " ") != strings.Join(want, " ") || charts != wantCharts {
		t.Errorf("built %v with charts=%s, want %v with charts=%s", got, charts, want, wantCharts)
	}
}

func TestArtifactsPlanBuildsNothingForAChangeNoImageIsBuiltFrom(t *testing.T) {
	r := newArtifactsRepo(t, liveWorkflow(t))
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"infra/helmfile/environments/preprod.yaml": "pins", "CHANGELOG.md": "entry"})
	images, charts := r.selectSince(base)
	expectImages(t, images, charts, nil, "false")
}

func TestArtifactsPlanBuildsWhatACancelledRunLeftBehind(t *testing.T) {
	r := newArtifactsRepo(t, liveWorkflow(t))
	base := r.git("rev-parse", "HEAD")
	// The run of this commit was cancelled by the next push, so nothing built it.
	r.commit(map[string]string{"pkg/shared/types.go": "package shared"})
	r.commit(map[string]string{"infra/helmfile/environments/staging.yaml": "pins"})
	images, charts := r.selectSince(base)
	expectImages(t, images, charts, []string{
		"loopruntime-api", "loopruntime-app-operator", "loopruntime-platform-operator", "loopruntime-tenant-operator",
		"loopruntime-preview-operator", "loopruntime-registry-token-minter", "loopruntime-cell-operator", "loopruntime-ops",
	}, "false")
}

func TestArtifactsPlanBuildsEverythingWithoutAUsableBase(t *testing.T) {
	r := newArtifactsRepo(t, liveWorkflow(t))
	r.git("checkout", "-q", "--orphan", "elsewhere")
	foreign := r.commit(map[string]string{"other": "history"})
	r.git("checkout", "-q", "develop")
	r.commit(map[string]string{"infra/helmfile/environments/preprod.yaml": "pins"})

	for name, base := range map[string]string{"no green run": "", "not an ancestor": foreign, "unknown commit": strings.Repeat("e", 40)} {
		t.Run(name, func(t *testing.T) {
			images, charts := r.selectSince(base)
			expectImages(t, images, charts, everyImage(t), "true")
		})
	}
}

func TestArtifactsPlanBuildsOnlyTheImageWhoseDirectoryChanged(t *testing.T) {
	r := newArtifactsRepo(t, liveWorkflow(t))
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"infra/images/minio/Dockerfile": "FROM scratch"})
	images, charts := r.selectSince(base)
	expectImages(t, images, charts, []string{"loopruntime-minio"}, "false")
}

// A filter may name one file: the clone runner and the edge (its resolver) are built from
// the API module, so a change of api/go.mod rebuilds them with the API, and a file that
// only starts with that name rebuilds the API alone.
func TestArtifactsPlanBuildsTheImageOfAChangedFileItNames(t *testing.T) {
	r := newArtifactsRepo(t, liveWorkflow(t))
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"api/go.mod": "module x"})
	images, charts := r.selectSince(base)
	expectImages(t, images, charts, []string{"loopruntime-api", "loopruntime-clone-runner", "loopedge"}, "false")

	base = r.git("rev-parse", "HEAD")
	r.commit(map[string]string{"api/go.mod.orig": "module x"})
	images, charts = r.selectSince(base)
	expectImages(t, images, charts, []string{"loopruntime-api"}, "false")
}

// The loopedge image carries the edge resolver beside Caddy (#1632). A change of the
// resolver, or of the store client it reads with, must reach the fleet's image.
func TestArtifactsPlanRebuildsTheEdgeWhenItsResolverChanges(t *testing.T) {
	for _, file := range []string{
		"api/cmd/edge-resolver/main.go",
		"api/internal/edgeresolver/resolver.go",
		"api/internal/builds/cloudfrontkvs/client.go",
	} {
		t.Run(file, func(t *testing.T) {
			r := newArtifactsRepo(t, liveWorkflow(t))
			base := r.git("rev-parse", "HEAD")
			r.commit(map[string]string{file: "package x"})
			images, charts := r.selectSince(base)
			expectImages(t, images, charts, []string{"loopruntime-api", "loopedge"}, "false")
		})
	}
}

func TestArtifactsPlanBuildsAnImageTheBaseRunDidNotHave(t *testing.T) {
	// The workflow at the base commit had no loopedge yet, so that green run never built it.
	older := strings.Replace(liveWorkflow(t), `"image":"loopedge"`, `"image":"not-yet-added"`, 1)
	if older == liveWorkflow(t) {
		t.Fatal(`the live matrix has no "image":"loopedge" entry to remove; pick another image`)
	}
	r := newArtifactsRepo(t, older)
	base := r.git("rev-parse", "HEAD")
	r.commit(map[string]string{releaseArtifactsWorkflow: liveWorkflow(t)})
	images, charts := r.selectSince(base)
	expectImages(t, images, charts, []string{"loopedge"}, "false")
}
