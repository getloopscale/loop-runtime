// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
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

// fetchHarness stubs helmfile and helm. helmfile lists metrics-server from a Helm repository,
// karpenter-crd from public ECR and loopsandbox, our own chart, from GHCR; helm pull writes a
// package with the given content. Every helm call is recorded.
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
	return bin, calls
}

func fetchLock(t *testing.T, reviewed string) string {
	t.Helper()
	sum := sha256Hex([]byte(reviewed))
	return writeChartLock(t, "metrics-server "+fetchMetricsServerVersion+" "+sum+
		"\nkarpenter-crd "+shareVersion+" "+sum+" sha256:"+ociSourceDigest+
		"\nloopsandbox "+ociChartVersion+" "+sum+" sha256:"+ociOtherDigest)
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
		"helm pull oci://" + shareMirror + "/karpenter-crd:" + shareVersion + "@sha256:" + ociSourceDigest + " ",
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
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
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
