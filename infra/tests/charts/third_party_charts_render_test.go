// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Every third-party chart the helmfiles install is rendered here at its pinned version with
// the values the helmfile passes. A key the policy-controller chart's schema refuses once
// passed every check and failed the staging deploy (#586).
//
// These tests need the network. A chart that cannot be downloaded is a failure, never a
// skip: a skipped render reads like a chart that accepts our values.

// chartCacheEnv names a directory that keeps the downloaded charts between runs. CI sets it.
const chartCacheEnv = "LOOP_RUNTIME_CHART_CACHE"

// remoteChart is a chart at one version in the repository it is published to.
type remoteChart struct {
	url, name, version string
	oci                bool
}

func TestThirdPartyChartsAcceptOurValues(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "infra", "helmfile", "*.helmfile.yaml.gotmpl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no helmfile found (%v)", err)
	}
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		for _, file := range files {
			helmfile := filepath.Base(file)
			clusters := []string{strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl")}
			if helmfile == "cell.helmfile.yaml.gotmpl" {
				clusters = []string{"cell-0", "cell-1"}
			}
			for _, cluster := range clusters {
				extraEnv := slices.Concat(helmfileBuildEnv, outputs)
				if len(clusters) > 1 {
					extraEnv = append(extraEnv, "LOOP_RUNTIME_CELL_CONTEXT="+cluster)
				}
				repos := upstreamRepositories(t, helmfile, env, extraEnv)
				rendered := 0
				for _, r := range listReleases(t, helmfile, env, extraEnv) {
					if !r.Installed || !isThirdParty(t, r, repos) {
						continue
					}
					rendered++
					t.Run(strings.Join([]string{env, cluster, r.Name}, "/"), func(t *testing.T) {
						t.Parallel()
						if out := renderThirdPartyRelease(t, helmfile, env, r.Name, extraEnv...); !strings.Contains(out, "\nkind: ") {
							t.Errorf("%s renders no object", r.Chart)
						}
					})
				}
				if rendered == 0 {
					t.Errorf("%s installs no third-party chart in %s %s: the release list is wrong", helmfile, env, cluster)
				}
			}
		}
	}
}

func TestAChartThatCannotBeDownloadedIsAnError(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	dir, err := downloadChart(remoteChart{url: down.URL, name: "some-chart", version: "1.0.0"}, t.TempDir(), 0)
	if err == nil {
		t.Fatalf("a repository that answers 503 gave the chart %s", dir)
	}
}

// listReleases reads the releases from the helmfile itself, so a chart added there is
// rendered without a change here.
func listReleases(t *testing.T, helmfile, env string, extraEnv []string) []listedRelease {
	t.Helper()
	out := helmfileRun(t, extraEnv, "-f", "infra/helmfile/"+helmfile, "-e", env, "list", "--skip-charts", "--output=json")
	var releases []listedRelease
	if err := json.Unmarshal([]byte(out), &releases); err != nil {
		t.Fatalf("decode the releases of %s in %s: %v", helmfile, env, err)
	}
	return releases
}

func isLocalChart(chart string) bool { return strings.HasPrefix(chart, ".") }

// ourChartRegistry holds the charts our own repositories publish. They are private, and a
// pull request has no credential for them.
const ourChartRegistry = "ghcr.io/getloopscale/"

// isOurPrivateChart says whether a repository URL holds charts of ours, which a pull request
// cannot pull. The public copies of third-party charts (ociChartCopies) are not.
func isOurPrivateChart(url string) bool {
	return url != ociChartCopies && strings.HasPrefix(url, ourChartRegistry)
}

// isThirdParty says whether a release installs a chart somebody else publishes: directly, or
// through a chart of ours that only wraps it (velero, opencost).
func isThirdParty(t *testing.T, r listedRelease, repos map[string]builtRepository) bool {
	t.Helper()
	if isLocalChart(r.Chart) {
		return len(remoteDependencies(t, localChartDir(t, r.Chart))) > 0
	}
	repo, _, _ := strings.Cut(r.Chart, "/")
	url := repos[repo].URL
	return !isOurPrivateChart(url)
}

// upstreamRepositories returns a helmfile's chart repositories by name. Staging reads the
// same charts from a private mirror, which the empty chartMirror turns off.
func upstreamRepositories(t *testing.T, helmfile, env string, extraEnv []string) map[string]builtRepository {
	t.Helper()
	repos := map[string]builtRepository{}
	for _, r := range builtRepositoriesWith(t, slices.Concat(helmfileBuildEnv, extraEnv), helmfile, env, upstreamCharts...) {
		repos[r.Name] = r
	}
	return repos
}

func localChartDir(t *testing.T, chart string) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "infra", "helmfile", chart)
}

// remoteDependencies returns the dependencies a chart of ours takes from a repository, at
// the versions its Chart.lock holds.
func remoteDependencies(t *testing.T, chartDir string) []remoteChart {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chartDir, "Chart.lock"))
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	}
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Dependencies []struct{ Name, Version, Repository string }
	}
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		t.Fatalf("decode the dependencies of %s: %v", chartDir, err)
	}
	var remote []remoteChart
	for _, d := range chart.Dependencies {
		if d.Repository == "" || strings.HasPrefix(d.Repository, "file://") {
			continue
		}
		url, oci := strings.CutPrefix(d.Repository, "oci://")
		remote = append(remote, remoteChart{url: url, name: d.Name, version: d.Version, oci: oci})
	}
	return remote
}

// renderThirdPartyRelease renders one release through helmfile, which passes the chart the
// same values files and `set` entries as a sync does. Only the place the chart is read from
// changes: the copy downloaded here.
func renderThirdPartyRelease(t *testing.T, helmfile, env, release string, extraEnv ...string) string {
	t.Helper()
	releases := listReleases(t, helmfile, env, extraEnv)
	i := slices.IndexFunc(releases, func(r listedRelease) bool { return r.Name == release })
	if i < 0 {
		t.Fatalf("%s has no release %s in %s", helmfile, release, env)
	}
	r := releases[i]

	var chartDir string
	if isLocalChart(r.Chart) {
		chartDir = wrapperWithDependencies(t, localChartDir(t, r.Chart))
	} else {
		chartDir = fetchChart(t, pinnedChart(t, helmfile, env, r, extraEnv))
	}
	out, stderr, err := helmfileRunResult(t, extraEnv,
		"-f", "infra/helmfile/"+helmfile, "-e", env, "--selector", "name="+release, "--chart", chartDir, "template")
	if err != nil {
		// Helm's own message comes last, after the command line helmfile repeats.
		t.Fatalf("helm refuses %s %s with our %s values: %v\n%s", r.Chart, r.Version, env, err, stderr[max(0, len(stderr)-3000):])
	}
	return out
}

// pinnedChart resolves a release's chart to its upstream repository.
func pinnedChart(t *testing.T, helmfile, env string, r listedRelease, extraEnv []string) remoteChart {
	t.Helper()
	if r.Version == "" {
		t.Fatalf("%s pins no version for %s", helmfile, r.Chart)
	}
	name, chart, _ := strings.Cut(r.Chart, "/")
	repo, ok := upstreamRepositories(t, helmfile, env, extraEnv)[name]
	if !ok {
		t.Fatalf("%s has no repository %s", helmfile, name)
	}
	return remoteChart{url: repo.URL, name: chart, version: chartVersion(r.Version), oci: repo.OCI}
}

// chartVersion drops the digest a preprod release appends to its version. The digest names
// the package in preprod's mirror; the upstream repository knows the chart by version only.
func chartVersion(version string) string {
	v, _, _ := strings.Cut(version, "@")
	return v
}

// wrapperWithDependencies copies a chart of ours and adds the charts it depends on, so the
// working tree stays as it is.
func wrapperWithDependencies(t *testing.T, chartDir string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), filepath.Base(chartDir))
	if err := os.CopyFS(dir, os.DirFS(chartDir)); err != nil {
		t.Fatal(err)
	}
	for _, d := range remoteDependencies(t, chartDir) {
		target := filepath.Join(dir, "charts", d.name)
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(target, os.DirFS(fetchChart(t, d))); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type chartDownload struct {
	once sync.Once
	dir  string
	err  error
}

var (
	chartDownloads sync.Map // remoteChart to *chartDownload
	chartCacheRoot = sync.OnceValues(func() (string, error) {
		if dir := os.Getenv(chartCacheEnv); dir != "" {
			return dir, os.MkdirAll(dir, 0o755)
		}
		return os.MkdirTemp("", "third-party-charts-")
	})
)

// fetchChart returns the directory of an unpacked chart, downloaded once per run.
func fetchChart(t *testing.T, c remoteChart) string {
	t.Helper()
	root, err := chartCacheRoot()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := chartDownloads.LoadOrStore(c, &chartDownload{})
	d := entry.(*chartDownload)
	d.once.Do(func() { d.dir, d.err = downloadChart(c, root, 5*time.Second) })
	if d.err != nil {
		t.Fatal(d.err)
	}
	return d.dir
}

var notInAFileName = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

// downloadChart pulls a chart into root, trying three times with a pause between them, and
// returns its directory. One already there is used as it is.
func downloadChart(c remoteChart, root string, pause time.Duration) (string, error) {
	home := filepath.Join(root, notInAFileName.ReplaceAllString(c.url+"_"+c.name+"_"+c.version, "_"))
	dir := filepath.Join(home, c.name)
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err == nil {
		return dir, nil
	}
	args := []string{"pull", c.name, "--repo", c.url}
	if c.oci {
		args = []string{"pull", "oci://" + c.url + "/" + c.name}
	}
	var failure error
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(pause)
		}
		// A pull that stops halfway must not leave a directory the next run would trust.
		partial, err := os.MkdirTemp(root, "partial-")
		if err != nil {
			return "", err
		}
		cmd := exec.Command("helm", append(slices.Clone(args), "--version", c.version, "--untar", "--untardir", partial)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			failure = fmt.Errorf("download %s %s from %s: %w: %s", c.name, c.version, c.url, err, strings.TrimSpace(stderr.String()))
			_ = os.RemoveAll(partial)
			continue
		}
		return dir, os.Rename(partial, home)
	}
	return "", failure
}
