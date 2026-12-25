// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A chart published to an OCI registry reaches preprod's mirror as the same manifest, copied by
// its digest, so the digest in the mirror is the source's: it is known, and locked, before the
// push, and the source's signature and provenance still name it. helm pull and helm push would
// build a new manifest with the time of the push in it.

const (
	ociSourceDigest = "5050505050505050505050505050505050505050505050505050505050505050"
	ociOtherDigest  = "6060606060606060606060606060606060606060606060606060606060606060"
	ociChartVersion = "0.5.0-sha-1234567"
	preprodMirror   = "697741969364.dkr.ecr.us-east-1.amazonaws.com/loopscale-charts"
)

// ociChartMirrorHarness stubs helmfile, helm, oras and aws. helmfile lists one chart from an OCI
// registry, loopsandbox on ghcr.io/getloopscale/charts; helm pull writes a package with the given
// content; oras resolve answers the source digest for the source and mirrorDigest for the
// mirror, or fails for the mirror when mirrorDigest is empty. Every call is recorded.
func ociChartMirrorHarness(t *testing.T, packageContent, mirrorDigest string) (bin, calls string) {
	t.Helper()
	bin = t.TempDir()
	calls = filepath.Join(bin, "calls")
	writeStub(t, bin, "helmfile", `case " $* " in
  *" list "*) echo '[{"chart":"loopsandbox/loopsandbox","version":"`+ociChartVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: loopsandbox\n  url: ghcr.io/getloopscale/charts\n  oci: true\n' ;;
esac
`)
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+calls+`"
case "$1 $2" in
  "registry login") cat >/dev/null ;;
  "show chart") [ -n "`+mirrorDigest+`" ] || exit 1 ;;
esac
if [ "$1" = pull ]; then
  while [ $# -gt 0 ]; do [ "$1" = --destination ] && dest=$2; shift; done
  printf '%s' '`+packageContent+`' >"$dest/loopsandbox-`+ociChartVersion+`.tgz"
  echo "Digest: sha256:`+ociSourceDigest+`"
fi
exit 0
`)
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
case "$1" in
  login) cat >/dev/null ;;
  resolve)
    case "$2" in
      ghcr.io/*) echo "sha256:`+ociSourceDigest+`" ;;
      *) [ -n "`+mirrorDigest+`" ] || { echo "not found" >&2; exit 1; }; echo "sha256:`+mirrorDigest+`" ;;
    esac ;;
esac
exit 0
`)
	writeStub(t, bin, "aws", `echo "aws $*" >>"`+calls+`"; echo ecr-token`)
	return bin, calls
}

func TestChartMirrorPushCopiesAnOCIChartByItsSourceDigest(t *testing.T) {
	sum := sha256Hex([]byte("the reviewed package"))
	// The mirror answers the source digest once the copy is done.
	bin, calls := ociChartMirrorHarness(t, "the reviewed package", "")
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sum+" sha256:"+ociSourceDigest)
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
case "$1" in
  login) cat >/dev/null ;;
  cp) touch "`+bin+`/copied" ;;
  resolve)
    case "$2" in
      ghcr.io/*) echo "sha256:`+ociSourceDigest+`" ;;
      *) [ -f "`+bin+`/copied" ] || { echo "not found" >&2; exit 1; }; echo "sha256:`+ociSourceDigest+`" ;;
    esac ;;
esac
exit 0
`)
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{
		"oras cp ghcr.io/getloopscale/charts/loopsandbox@sha256:" + ociSourceDigest + " " + preprodMirror + "/loopsandbox\n",
		"oras tag " + preprodMirror + "/loopsandbox@sha256:" + ociSourceDigest + " " + ociChartVersion + "\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the chart was not copied by its source digest and tagged; want %q among:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "helm push") {
		t.Errorf("an OCI chart was repackaged with helm push:\n%s", data)
	}
	if !strings.Contains(string(data), "helm pull oci://ghcr.io/getloopscale/charts/loopsandbox:"+ociChartVersion+"@sha256:"+ociSourceDigest) {
		t.Errorf("the package was not checked against the lock by the source digest:\n%s", data)
	}
}

// The lock's sha256 is the package's; a source digest that names another package is refused
// before anything is copied.
func TestChartMirrorPushRefusesAnOCIChartWhosePackageTheLockDoesNotRecord(t *testing.T) {
	bin, calls := ociChartMirrorHarness(t, "moved upstream", "")
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err == nil || !strings.Contains(out, "loopsandbox "+ociChartVersion) {
		t.Fatalf("a package with another sha256 must fail and be named, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras cp") || strings.Contains(string(data), "helm push") {
		t.Errorf("the package was copied:\n%s", data)
	}
}

// A chart the mirror already holds under another digest was repackaged before the copy by
// digest existed; the tag is immutable, so the run says what to remove instead of passing.
func TestChartMirrorPushRefusesAMirroredOCIChartWithAnotherDigest(t *testing.T) {
	bin, calls := ociChartMirrorHarness(t, "the reviewed package", ociOtherDigest)
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err == nil || !strings.Contains(out, ociOtherDigest) || !strings.Contains(out, ociSourceDigest) {
		t.Fatalf("a mirrored chart with another digest must fail and name both digests, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras cp") {
		t.Errorf("the chart was copied over the immutable tag:\n%s", data)
	}
}

// The digest preprod pins is the one the lock records from the source, and the mirror must hold
// that same manifest.
func TestChartMirrorDigestsRecordsTheSourceDigestOfAnOCIChart(t *testing.T) {
	bin, _ := ociChartMirrorHarness(t, "the reviewed package", ociSourceDigest)
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	digests := filepath.Join(t.TempDir(), "preprod.charts.digests.yaml")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_LOCK=" + lock, "CHART_MIRROR_DIGESTS=" + digests}, "digests")
	if err != nil {
		t.Fatalf("chart-mirror.sh digests: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(digests)
	if !strings.Contains(string(data), `"`+ociChartVersion+`": "@sha256:`+ociSourceDigest+`"`) {
		t.Errorf("the digests file does not pin the source digest:\n%s", data)
	}
}

func TestChartMirrorDigestsRefusesAMirrorDigestOtherThanTheSource(t *testing.T) {
	bin, _ := ociChartMirrorHarness(t, "the reviewed package", ociOtherDigest)
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	digests := filepath.Join(t.TempDir(), "preprod.charts.digests.yaml")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_LOCK=" + lock, "CHART_MIRROR_DIGESTS=" + digests}, "digests")
	if err == nil || !strings.Contains(out, ociOtherDigest) || !strings.Contains(out, ociSourceDigest) {
		t.Fatalf("a mirror digest other than the source's must fail and name both, got err %v:\n%s", err, out)
	}
	if _, statErr := os.Stat(digests); statErr == nil {
		t.Errorf("the digests file was written after the check failed")
	}
}

// lock records, for a chart from an OCI registry, the digest of the source manifest next to the
// package's sha256.
func TestChartMirrorLockRecordsTheSourceDigestOfAnOCIChart(t *testing.T) {
	bin, _ := ociChartMirrorHarness(t, "the reviewed package", "")
	lock := filepath.Join(t.TempDir(), "preprod.charts.lock")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_LOCK=" + lock}, "lock")
	if err != nil {
		t.Fatalf("chart-mirror.sh lock: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(lock)
	want := "loopsandbox " + ociChartVersion + " " + sha256Hex([]byte("the reviewed package")) + " sha256:" + ociSourceDigest
	if !strings.Contains(string(data), want) {
		t.Errorf("the lock lacks %q:\n%s", want, data)
	}
}

// login runs wherever helm reads from the mirror: the preprod install and its preflight, which
// need helm alone. Only digests reads the mirror with oras, so login leaves oras out.
func TestChartMirrorLoginLogsInHelmAlone(t *testing.T) {
	bin, calls := ociChartMirrorHarness(t, "", "")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "GHCR_PULL_FILE=/nonexistent"}, "login")
	if err != nil {
		t.Fatalf("chart-mirror.sh login: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras ") {
		t.Errorf("login ran oras, which its callers may not have:\n%s", data)
	}
}

// digests resolves a chart copied by digest in the ECR mirror with oras, so it logs oras in to
// the mirror with the runner's own AWS identity before the first resolve, with or without a
// push before it.
func TestChartMirrorDigestsLogsOrasInToTheECRMirrorBeforeItResolves(t *testing.T) {
	bin, calls := ociChartMirrorHarness(t, "the reviewed package", ociSourceDigest)
	lock := writeChartLock(t, "loopsandbox "+ociChartVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	digests := filepath.Join(t.TempDir(), "preprod.charts.digests.yaml")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_LOCK=" + lock, "CHART_MIRROR_DIGESTS=" + digests}, "digests")
	if err != nil {
		t.Fatalf("chart-mirror.sh digests: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	text := string(data)
	login := strings.Index(text, "oras login 697741969364.dkr.ecr.us-east-1.amazonaws.com -u AWS --password-stdin")
	resolve := strings.Index(text, "oras resolve")
	if login < 0 || resolve < 0 || login > resolve {
		t.Errorf("oras must log in to the ECR mirror before its first resolve (login at %d, resolve at %d):\n%s", login, resolve, text)
	}
	if !strings.Contains(text, "aws ecr get-login-password --region us-east-1") {
		t.Errorf("the login does not use the runner's AWS identity:\n%s", text)
	}
}
