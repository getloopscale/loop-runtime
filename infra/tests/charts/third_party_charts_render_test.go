// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// Every third-party chart the helmfiles install is rendered here at its pinned version with
// the values the helmfile passes. A key the policy-controller chart's schema refuses once
// passed every check and failed the staging deploy (#586).
//
// These tests download nothing (#2006). A chart a helmfile installs is read from a package
// `infra/staging/chart-mirror.sh fetch` wrote to the directory chartCacheEnv names, checked
// against the sha256 thirdPartyChartLock records; a chart of ours that wraps one (velero,
// opencost) carries it vendored under charts/, checked against infra/helm/third-party-charts.sha256.
// helmfile runs with a proxy that refuses every connection. A chart that is missing is a
// failure, never a skip: a skipped render reads like a chart that accepts our values.

// chartCacheEnv names the directory chart-mirror.sh fetch filled. CI sets it.
const chartCacheEnv = "LOOP_RUNTIME_CHART_CACHE"

// thirdPartyChartLock records the sha256 of every third-party package the staging and preprod
// helmfiles install. Staging's mirror is checked against it as well.
const thirdPartyChartLock = "infra/helmfile/environments/preprod.charts.lock"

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

func TestALockedPackageIsUnpacked(t *testing.T) {
	root, sums := fetchedPackage(t, "some-chart", "1.0.0", "some-chart")
	dir, err := unpackLockedChart(sums, root, t.TempDir(), "some-chart", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err != nil {
		t.Errorf("the package was not unpacked: %v", err)
	}
}

func TestAChartThatWasNotFetchedIsAnErrorThatNamesTheFetch(t *testing.T) {
	root, sums := fetchedPackage(t, "some-chart", "1.0.0", "some-chart")
	if err := os.Remove(filepath.Join(root, "some-chart-1.0.0.tgz")); err != nil {
		t.Fatal(err)
	}
	_, err := unpackLockedChart(sums, root, t.TempDir(), "some-chart", "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "chart-mirror.sh fetch") {
		t.Fatalf("a package that is not there must fail and say how to fetch it, got %v", err)
	}
}

func TestAChartTheLockDoesNotRecordIsRefused(t *testing.T) {
	root, sums := fetchedPackage(t, "some-chart", "1.0.0", "some-chart")
	if _, err := unpackLockedChart(sums, root, t.TempDir(), "some-chart", "1.0.1"); err == nil || !strings.Contains(err.Error(), thirdPartyChartLock) {
		t.Fatalf("a version the lock does not record must fail and name the lock, got %v", err)
	}
}

func TestAPackageThatDiffersFromTheLockIsRefused(t *testing.T) {
	root, sums := fetchedPackage(t, "some-chart", "1.0.0", "some-chart")
	sums["some-chart 1.0.0"] = strings.Repeat("0", 64)
	if dir, err := unpackLockedChart(sums, root, t.TempDir(), "some-chart", "1.0.0"); err == nil {
		t.Fatalf("a package with another sha256 was unpacked to %s", dir)
	}
}

func TestAPackageThatWritesOutsideItsDirectoryIsRefused(t *testing.T) {
	root, sums := fetchedPackage(t, "some-chart", "1.0.0", "../escaped")
	dest := t.TempDir()
	if _, err := unpackLockedChart(sums, root, dest, "some-chart", "1.0.0"); err == nil {
		t.Fatal("a package with a path outside its directory was unpacked")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "escaped")); err == nil {
		t.Error("the package wrote outside its directory")
	}
}

// The render runs helmfile with offlineEnv: a chart that is downloaded fails the test.
func TestTheThirdPartyRenderCannotReachTheNetwork(t *testing.T) {
	cmd := exec.Command("helm", "show", "chart", "metrics-server", "--repo", "https://kubernetes-sigs.github.io/metrics-server")
	cmd.Env = append(os.Environ(), offlineEnv(t)...)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "proxyconnect") {
		t.Fatalf("helm reached a chart repository under offlineEnv (err %v):\n%s", err, out)
	}
}

// fetchedPackage writes a package of one chart, as chart-mirror.sh fetch names it, whose
// Chart.yaml sits under top, and the lock sums that record it.
func fetchedPackage(t *testing.T, name, version, top string) (root string, sums map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("apiVersion: v2\nname: " + name + "\nversion: " + version + "\n")
	if err := tw.WriteHeader(&tar.Header{Name: top + "/Chart.yaml", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, name+"-"+version+".tgz"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return root, map[string]string{name + " " + version: hex.EncodeToString(sum[:])}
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
// changes: the fetched package, or our wrapper with its vendored dependency.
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
		chartDir = localChartDir(t, r.Chart)
		// The wrapper's dependency must be vendored with its recorded sha256.
		if _, err := chartrender.NewOptions(chartDir, ""); err != nil {
			t.Fatalf("%s: %v", r.Chart, err)
		}
	} else {
		chartDir = fetchedChart(t, helmfile, r)
	}
	out, stderr, err := helmfileRunResult(t, slices.Concat(extraEnv, offlineEnv(t)),
		"-f", "infra/helmfile/"+helmfile, "-e", env, "--selector", "name="+release, "--chart", chartDir, "template")
	if err != nil {
		// Helm's own message comes last, after the command line helmfile repeats.
		t.Fatalf("helm refuses %s %s with our %s values: %v\n%s", r.Chart, r.Version, env, err, stderr[max(0, len(stderr)-3000):])
	}
	return out
}

// offlineEnv points every HTTP client helm and helmfile make at a proxy that refuses the
// connection, and gives helm empty homes, so no repository index or chart is read from a
// cache it did not fill here either.
func offlineEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	const deadProxy = "http://127.0.0.1:1"
	return []string{
		"HTTPS_PROXY=" + deadProxy, "https_proxy=" + deadProxy,
		"HTTP_PROXY=" + deadProxy, "http_proxy=" + deadProxy,
		"NO_PROXY=", "no_proxy=",
		"HELM_CACHE_HOME=" + filepath.Join(home, "cache"),
		"HELM_CONFIG_HOME=" + filepath.Join(home, "config"),
		"HELM_DATA_HOME=" + filepath.Join(home, "data"),
	}
}

// chartVersion drops the digest a preprod release appends to its version. The digest names
// the package in preprod's mirror; the lock knows the chart by version.
func chartVersion(version string) string {
	v, _, _ := strings.Cut(version, "@")
	return v
}

type unpackedChart struct {
	once sync.Once
	dir  string
	err  error
}

var (
	unpackedCharts sync.Map // "<chart> <version>" to *unpackedChart
	unpackRoot     = sync.OnceValues(func() (string, error) { return os.MkdirTemp("", "third-party-charts-") })
	lockedSums     = sync.OnceValues(func() (map[string]string, error) {
		root, err := chartrender.RepoRoot()
		if err != nil {
			return nil, err
		}
		return readChartLock(filepath.Join(root, thirdPartyChartLock))
	})
)

// fetchedChart returns the directory of a release's chart, unpacked once per run from the
// package chart-mirror.sh fetch wrote.
func fetchedChart(t *testing.T, helmfile string, r listedRelease) string {
	t.Helper()
	if r.Version == "" {
		t.Fatalf("%s pins no version for %s", helmfile, r.Chart)
	}
	_, name, _ := strings.Cut(r.Chart, "/")
	version := chartVersion(r.Version)
	cache := os.Getenv(chartCacheEnv)
	if cache == "" {
		t.Fatalf("%s is unset: it names the directory `infra/staging/chart-mirror.sh fetch <dir>` fills, and these tests download nothing", chartCacheEnv)
	}
	sums, err := lockedSums()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := unpackRoot()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := unpackedCharts.LoadOrStore(name+" "+version, &unpackedChart{})
	u := entry.(*unpackedChart)
	u.once.Do(func() { u.dir, u.err = unpackLockedChart(sums, cache, dest, name, version) })
	if u.err != nil {
		t.Fatal(u.err)
	}
	return u.dir
}

// readChartLock reads "<chart> <version> <sha256> [<source digest>]" lines into sha256 by
// "<chart> <version>".
func readChartLock(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sums := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 3 {
			return nil, fmt.Errorf("%s: %q is not \"<chart> <version> <sha256>\"", path, line)
		}
		sums[f[0]+" "+f[1]] = f[2]
	}
	return sums, nil
}

// unpackLockedChart unpacks root/<name>-<version>.tgz under dest and returns the chart's
// directory, once its sha256 matches the one sums records.
func unpackLockedChart(sums map[string]string, root, dest, name, version string) (string, error) {
	want, ok := sums[name+" "+version]
	if !ok {
		return "", fmt.Errorf("%s %s is not in %s: run CHART_MIRROR_ENV=preprod infra/staging/chart-mirror.sh lock and review the change", name, version, thirdPartyChartLock)
	}
	pkg := filepath.Join(root, name+"-"+version+".tgz")
	raw, err := os.ReadFile(pkg)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s %s was not fetched to %s: run infra/staging/chart-mirror.sh fetch %s", name, version, root, root)
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != want {
		return "", fmt.Errorf("%s has sha256 %s, and %s records %s for it", pkg, got, thirdPartyChartLock, want)
	}
	dir := filepath.Join(dest, notInAFileName.ReplaceAllString(name+"_"+version, "_"))
	if err := untar(raw, dir); err != nil {
		return "", fmt.Errorf("unpack %s: %w", pkg, err)
	}
	return filepath.Join(dir, name), nil
}

var notInAFileName = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

// untar writes the regular files of a gzipped tar under dir, and refuses a path that would
// land outside it.
func untar(raw []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		target := filepath.Join(dir, h.Name)
		if !strings.HasPrefix(target, dir+string(os.PathSeparator)) {
			return fmt.Errorf("%s lands outside %s", h.Name, dir)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}
