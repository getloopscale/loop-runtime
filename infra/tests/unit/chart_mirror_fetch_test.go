// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The chart tests download nothing (#2006): chart-mirror.sh fetch writes every third-party
// package the staging and preprod helmfiles install to a directory first, read from our public
// mirrors and checked against preprod.charts.lock, and the tests read only that directory.

const (
	fetchMetricsServerVersion = "3.12.1"
	// fetchSourceMirror is staging's chartMirror, which fetch reads a Helm repository chart from.
	fetchSourceMirror = "ghcr.io/getloopscale/charts"
)

// fetchHarness stubs helmfile, helm and curl. helmfile lists metrics-server from a Helm
// repository, karpenter-crd from public ECR and loopsandbox, our own chart, from GHCR; helm pull
// writes a package with the given content; curl answers as GHCR from bin/registry, which holds
// every reference the fetch records, each a chart manifest whose layer is that content. Every
// helm call is recorded.
func fetchHarness(t *testing.T, packageContent string) (bin, calls string) {
	t.Helper()
	bin = t.TempDir()
	calls = filepath.Join(bin, "calls")
	writeStub(t, bin, "helmfile", `case " $* " in
  *" list "*) echo '[{"chart":"metrics-server/metrics-server","version":"`+fetchMetricsServerVersion+`"},{"chart":"karpenter/karpenter-crd","version":"`+shareVersion+`@sha256:`+ociOtherDigest+`"},{"chart":"loopsandbox/loopsandbox","version":"`+ociChartVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: metrics-server\n  url: https://kubernetes-sigs.github.io/metrics-server\n- name: karpenter\n  url: public.ecr.aws/karpenter\n  oci: true\n- name: loopsandbox\n  url: ghcr.io/getloopscale/charts\n  oci: true\n' ;;
esac
`)
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+calls+`"
if [ "$1" = pull ]; then
  while [ $# -gt 0 ]; do [ "$1" = --destination ] && dest=$2; shift; done
  printf '%s' '`+packageContent+`' >"$dest/pulled.tgz"
fi
exit 0
`)
	writeStub(t, bin, "curl", `out=""; url=""
while [ $# -gt 0 ]; do
  case "$1" in -o) out=$2; shift ;; -H) shift ;; -*) ;; *) url=$1 ;; esac
  shift
done
case "$url" in *"/token?"*) echo '{"token":"anonymous"}'; exit 0 ;; esac
f="`+filepath.Join(bin, "registry")+`/${url#https://}"
[ -f "$f" ] || exit 22
cp "$f" "$out"
`)
	manifest, digest := chartManifest(t, packageContent)
	for _, ref := range []string{
		"ghcr.io/v2/getloopscale/charts/metrics-server/manifests/" + fetchMetricsServerVersion,
		"ghcr.io/v2/getloopscale/charts-by-digest/karpenter-crd/manifests/" + shareVersion,
		"ghcr.io/v2/getloopscale/charts-by-digest/karpenter-crd/manifests/" + digest,
		"ghcr.io/v2/getloopscale/charts/loopsandbox/manifests/" + digest,
	} {
		writeRegistryFile(t, bin, ref, manifest)
	}
	for _, repo := range []string{"getloopscale/charts/metrics-server", "getloopscale/charts-by-digest/karpenter-crd", "getloopscale/charts/loopsandbox"} {
		writeRegistryFile(t, bin, "ghcr.io/v2/"+repo+"/blobs/sha256:"+sha256Hex([]byte(packageContent)), []byte(packageContent))
		writeRegistryFile(t, bin, "ghcr.io/v2/"+repo+"/blobs/sha256:"+sha256Hex([]byte(chartConfig)), []byte(chartConfig))
	}
	return bin, calls
}

const chartConfig = `{"apiVersion":"v2","name":"chart","version":"1.0.0"}`

// chartManifest is the OCI manifest of a chart package with the given content, and its digest.
func chartManifest(t *testing.T, content string) (manifest []byte, digest string) {
	t.Helper()
	manifest = []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
		`"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:` + sha256Hex([]byte(chartConfig)) + `","size":` + fmt.Sprint(len(chartConfig)) + `},` +
		`"layers":[{"mediaType":"application/vnd.cncf.helm.chart.content.v1.tar+gzip","digest":"sha256:` + sha256Hex([]byte(content)) + `","size":` + fmt.Sprint(len(content)) + `}]}`)
	return manifest, "sha256:" + sha256Hex(manifest)
}

func writeRegistryFile(t *testing.T, bin, path string, body []byte) {
	t.Helper()
	full := filepath.Join(bin, "registry", path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fetchLock records the reviewed package for the three charts, and for the two OCI ones the
// digest of its manifest as their source digest.
func fetchLock(t *testing.T, reviewed string) string {
	t.Helper()
	sum := sha256Hex([]byte(reviewed))
	_, digest := chartManifest(t, reviewed)
	return writeChartLock(t, "metrics-server "+fetchMetricsServerVersion+" "+sum+
		"\nkarpenter-crd "+shareVersion+" "+sum+" "+digest+
		"\nloopsandbox "+ociChartVersion+" "+sum+" "+digest)
}

func runFetch(t *testing.T, bin, lock, dest string) (string, error) {
	t.Helper()
	return runChartMirror(t, bin, []string{"FETCH_LOCK=" + lock}, "fetch", dest)
}

func TestChartMirrorFetchReadsEveryThirdPartyPackageFromOurMirrors(t *testing.T) {
	bin, calls := fetchHarness(t, "the reviewed package")
	dest := t.TempDir()
	if out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest); err != nil {
		t.Fatalf("chart-mirror.sh fetch: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{
		"helm pull oci://" + fetchSourceMirror + "/metrics-server --version " + fetchMetricsServerVersion + " ",
		"helm pull oci://" + shareMirror + "/karpenter-crd:" + shareVersion + "@" + fetchDigest(t) + " ",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("want %q among the helm calls:\n%s", want, data)
		}
	}
	for _, name := range []string{"metrics-server-" + fetchMetricsServerVersion + ".tgz", "karpenter-crd-" + shareVersion + ".tgz"} {
		if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != "the reviewed package" {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// The chart tests do not render our own charts, and a pull request cannot read them.
func TestChartMirrorFetchLeavesOurOwnChartsOut(t *testing.T) {
	bin, calls := fetchHarness(t, "the reviewed package")
	dest := t.TempDir()
	if out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest); err != nil {
		t.Fatalf("chart-mirror.sh fetch: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "loopsandbox") {
		t.Errorf("fetch pulled our own chart:\n%s", data)
	}
}

// A mirror tag names a package; it cannot swap one the lock did not review.
func TestChartMirrorFetchRefusesAPackageTheLockDoesNotRecord(t *testing.T) {
	bin, _ := fetchHarness(t, "moved in the mirror")
	dest := t.TempDir()
	out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest)
	if err == nil || !strings.Contains(out, "metrics-server "+fetchMetricsServerVersion) {
		t.Fatalf("a package with another sha256 must fail and be named, got err %v:\n%s", err, out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("fetch wrote %d files for a package it refused", len(entries))
	}
}

func TestChartMirrorFetchRefusesAChartTheLockDoesNotHold(t *testing.T) {
	bin, calls := fetchHarness(t, "the reviewed package")
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" "+fetchDigest(t))
	out, err := runFetch(t, bin, lock, t.TempDir())
	if err == nil || !strings.Contains(out, "metrics-server "+fetchMetricsServerVersion+" is not in") {
		t.Fatalf("a chart the lock does not hold must fail and be named, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "metrics-server") {
		t.Errorf("a chart the lock does not hold was pulled:\n%s", data)
	}
}

// A cached package that matches the lock is kept, and nothing is read for it.
func TestChartMirrorFetchKeepsAPackageThatMatchesTheLock(t *testing.T) {
	bin, calls := fetchHarness(t, "the reviewed package")
	dest := t.TempDir()
	for _, name := range []string{"metrics-server-" + fetchMetricsServerVersion + ".tgz", "karpenter-crd-" + shareVersion + ".tgz"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("the reviewed package"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest); err != nil {
		t.Fatalf("chart-mirror.sh fetch: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "helm pull") {
		t.Errorf("fetch pulled a package the directory already held:\n%s", data)
	}
}

// The chart tests render the staging and the preprod releases: a chart only one of them
// installs is fetched too.
func TestChartMirrorFetchCoversTheStagingAndThePreprodHelmfiles(t *testing.T) {
	bin, _ := fetchHarness(t, "the reviewed package")
	writeStub(t, bin, "helmfile", `case " $* " in
  *" -e staging "*" list "*) echo '[{"chart":"metrics-server/metrics-server","version":"`+fetchMetricsServerVersion+`"}]' ;;
  *" -e preprod "*" list "*) echo '[{"chart":"karpenter/karpenter-crd","version":"`+shareVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: metrics-server\n  url: https://kubernetes-sigs.github.io/metrics-server\n- name: karpenter\n  url: public.ecr.aws/karpenter\n  oci: true\n' ;;
esac
`)
	dest := t.TempDir()
	if out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest); err != nil {
		t.Fatalf("chart-mirror.sh fetch: %v\n%s", err, out)
	}
	for _, name := range []string{"metrics-server-" + fetchMetricsServerVersion + ".tgz", "karpenter-crd-" + shareVersion + ".tgz"} {
		if _, err := os.Stat(filepath.Join(dest, name)); err != nil {
			t.Errorf("%s was not fetched: %v", name, err)
		}
	}
}

// fetchDigest is the manifest digest of the reviewed package in fetchHarness's registry.
func fetchDigest(t *testing.T) string {
	t.Helper()
	_, digest := chartManifest(t, "the reviewed package")
	return digest
}

// The chart tests serve every OCI reference the helmfiles name from what the fetch recorded
// (chart_registry_proxy_test.go): staging's mirror by tag, the copies by tag and by source
// digest, and our own charts by source digest.
func TestChartMirrorFetchRecordsTheOCIReferencesTheHelmfilesName(t *testing.T) {
	bin, _ := fetchHarness(t, "the reviewed package")
	dest := t.TempDir()
	if out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest); err != nil {
		t.Fatalf("chart-mirror.sh fetch: %v\n%s", err, out)
	}
	digest := fetchDigest(t)
	for _, path := range []string{
		"oci/getloopscale/charts/metrics-server/manifests/" + fetchMetricsServerVersion,
		"oci/getloopscale/charts/metrics-server/manifests/" + digest,
		"oci/getloopscale/charts-by-digest/karpenter-crd/manifests/" + shareVersion,
		"oci/getloopscale/charts-by-digest/karpenter-crd/manifests/" + digest,
		"oci/getloopscale/charts/loopsandbox/manifests/" + digest,
		"oci/blobs/" + sha256Hex([]byte("the reviewed package")),
		"oci/blobs/" + sha256Hex([]byte(chartConfig)),
	} {
		if _, err := os.Stat(filepath.Join(dest, path)); err != nil {
			t.Errorf("%s was not recorded: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "oci/getloopscale/charts/karpenter-crd")); err == nil {
		t.Error("a chart staging's mirror does not hold was recorded from it")
	}
}

// A manifest whose chart layer is not the package the lock records is not recorded.
func TestChartMirrorFetchRefusesAManifestWhoseLayerIsNotTheLockedPackage(t *testing.T) {
	bin, _ := fetchHarness(t, "the reviewed package")
	other, _ := chartManifest(t, "moved in the mirror")
	writeRegistryFile(t, bin, "ghcr.io/v2/getloopscale/charts/metrics-server/manifests/"+fetchMetricsServerVersion, other)
	writeRegistryFile(t, bin, "ghcr.io/v2/getloopscale/charts/metrics-server/blobs/sha256:"+sha256Hex([]byte("moved in the mirror")), []byte("moved in the mirror"))
	dest := t.TempDir()
	out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), dest)
	if err == nil || !strings.Contains(out, "metrics-server") {
		t.Fatalf("a manifest with another chart layer must fail and be named, got err %v:\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "oci/getloopscale/charts/metrics-server/manifests", fetchMetricsServerVersion)); err == nil {
		t.Error("the manifest was recorded")
	}
}

// A registry that answers a digest with another manifest is refused.
func TestChartMirrorFetchRefusesAManifestThatIsNotTheDigestItWasAskedFor(t *testing.T) {
	bin, _ := fetchHarness(t, "the reviewed package")
	manifest, digest := chartManifest(t, "the reviewed package")
	writeRegistryFile(t, bin, "ghcr.io/v2/getloopscale/charts/loopsandbox/manifests/"+digest, append(manifest, ' '))
	out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), t.TempDir())
	if err == nil || !strings.Contains(out, "loopsandbox") {
		t.Fatalf("a manifest that is not its digest must fail and be named, got err %v:\n%s", err, out)
	}
}

// A blob whose content is not the digest it was read by is not recorded.
func TestChartMirrorFetchRefusesABlobThatIsNotItsDigest(t *testing.T) {
	bin, _ := fetchHarness(t, "the reviewed package")
	for _, repo := range []string{"getloopscale/charts/metrics-server", "getloopscale/charts-by-digest/karpenter-crd", "getloopscale/charts/loopsandbox"} {
		writeRegistryFile(t, bin, "ghcr.io/v2/"+repo+"/blobs/sha256:"+sha256Hex([]byte(chartConfig)), []byte(`{"name":"swapped"}`))
	}
	out, err := runFetch(t, bin, fetchLock(t, "the reviewed package"), t.TempDir())
	if err == nil || !strings.Contains(out, "sha256:"+sha256Hex([]byte(chartConfig))) {
		t.Fatalf("a blob that is not its digest must fail and be named, got err %v:\n%s", err, out)
	}
}
