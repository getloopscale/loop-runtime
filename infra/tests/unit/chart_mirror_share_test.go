// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// CI renders the pre-prod helmfiles without pre-prod's ECR mirror, which it cannot read, and
// `helmfile build` pulls every OCI chart. A pull of Karpenter's chart from public ECR failed the
// CI gate of a pull request that touched no chart (#1191). chart-mirror.sh share copies the
// third-party charts pre-prod pins by their source digest to the GHCR mirror, as they are, so CI
// reads the same manifests from a registry of ours.

const (
	shareMirror  = "ghcr.io/getloopscale/charts-by-digest"
	shareVersion = "1.15.5"
)

// shareHarness stubs helmfile, helm and oras. helmfile lists karpenter-crd from public ECR and
// loopsandbox, our own private chart, from GHCR; oras resolve answers the source digest for a
// source and, for the mirror, the source digest once oras cp ran, and fails a read without a
// login when the file private exists in bin. Every call is recorded.
func shareHarness(t *testing.T, packageContent string) (bin, calls string) {
	t.Helper()
	bin = t.TempDir()
	calls = filepath.Join(bin, "calls")
	writeStub(t, bin, "helmfile", `case " $* " in
  *" list "*) echo '[{"chart":"karpenter/karpenter-crd","version":"`+shareVersion+`"},{"chart":"loopsandbox/loopsandbox","version":"`+ociChartVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: karpenter\n  url: public.ecr.aws/karpenter\n  oci: true\n- name: loopsandbox\n  url: ghcr.io/getloopscale/charts\n  oci: true\n' ;;
esac
`)
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+calls+`"
case "$1 $2" in
  "registry login") cat >/dev/null ;;
esac
if [ "$1" = pull ]; then
  while [ $# -gt 0 ]; do [ "$1" = --destination ] && dest=$2; shift; done
  printf '%s' '`+packageContent+`' >"$dest/chart.tgz"
fi
exit 0
`)
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
case "$1" in
  login) cat >/dev/null ;;
  cp) touch "`+bin+`/copied" ;;
  resolve)
    ref=""; anonymous=""
    for a in "$@"; do ref=$a; [ "$a" = --registry-config ] && anonymous=1; done
    if [ -n "$anonymous" ] && [ -f "`+bin+`/private" ]; then echo "unauthorized" >&2; exit 1; fi
    case "$ref" in
      public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`" ;;
      *) [ -f "`+bin+`/copied" ] || { echo "not found" >&2; exit 1; }; echo "sha256:`+ociSourceDigest+`" ;;
    esac ;;
esac
exit 0
`)
	return bin, calls
}

var shareEnv = []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR=" + shareMirror, "CHART_MIRROR_USERNAME=bot", "CHART_MIRROR_TOKEN=unused"}

func shareLock(t *testing.T, reviewed string) string {
	t.Helper()
	return writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte(reviewed))+" sha256:"+ociSourceDigest+
		"\nloopsandbox "+ociChartVersion+" "+sha256Hex([]byte(reviewed))+" sha256:"+ociOtherDigest)
}

func TestChartMirrorShareCopiesAThirdPartyChartByItsSourceDigest(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+shareLock(t, "the reviewed package")), "share")
	if err != nil {
		t.Fatalf("chart-mirror.sh share: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	want := "oras cp public.ecr.aws/karpenter/karpenter-crd@sha256:" + ociSourceDigest + " " + shareMirror + "/karpenter-crd\n"
	if !strings.Contains(string(data), want) {
		t.Errorf("the chart was not copied by its source digest; want %q among:\n%s", want, data)
	}
	if strings.Contains(string(data), "helm push") {
		t.Errorf("a chart was repackaged with helm push:\n%s", data)
	}
}

// loopsandbox's chart is private; the GHCR mirror of third-party charts is public.
func TestChartMirrorShareLeavesOurOwnChartsWhereTheyAre(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+shareLock(t, "the reviewed package")), "share")
	if err != nil {
		t.Fatalf("chart-mirror.sh share: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "loopsandbox") {
		t.Errorf("share touched our own chart:\n%s", data)
	}
}

func TestChartMirrorShareRefusesAPackageTheLockDoesNotRecord(t *testing.T) {
	bin, calls := shareHarness(t, "moved upstream")
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+shareLock(t, "the reviewed package")), "share")
	if err == nil || !strings.Contains(out, "karpenter-crd "+shareVersion) {
		t.Fatalf("a package with another sha256 must fail and be named, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras cp") {
		t.Errorf("the package was copied:\n%s", data)
	}
}

// Staging pins no chart by its source digest: share has nothing to read there.
func TestChartMirrorShareNeedsALock(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+filepath.Join(t.TempDir(), "none.lock")), "share")
	if err == nil || !strings.Contains(out, "none.lock") {
		t.Fatalf("share without a lock must fail and name it, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras cp") {
		t.Errorf("a chart was copied without a lock:\n%s", data)
	}
}

// The CI reads the copies without a login: a copy it cannot read fails the run, by name.
func TestChartMirrorShareRefusesACopyThatNeedsALogin(t *testing.T) {
	bin, _ := shareHarness(t, "the reviewed package")
	if err := os.WriteFile(filepath.Join(bin, "private"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+shareLock(t, "the reviewed package")), "share")
	if err == nil || !strings.Contains(out, shareMirror+"/karpenter-crd@sha256:"+ociSourceDigest) {
		t.Fatalf("a copy that needs a login must fail and be named, got err %v:\n%s", err, out)
	}
}

// A helmfile that cannot render its repositories is a failure, not a shorter list of charts,
// even when the helmfiles before it already named every chart of the lock.
func TestChartMirrorShareFailsWhenTheRepositoriesDoNotRender(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "helmfile", `case " $* " in
  *secrets.helmfile*" build "*) exit 1 ;;
  *" list "*) echo '[{"chart":"karpenter/karpenter-crd","version":"`+shareVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: karpenter\n  url: public.ecr.aws/karpenter\n  oci: true\n' ;;
esac
`)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err == nil || !strings.Contains(out, "helmfile exited 1") {
		t.Fatalf("a failed render must fail the run, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras cp") {
		t.Errorf("a chart was copied after the failed render:\n%s", data)
	}
}

// A version the lock stages ahead of the helmfiles is copied too, so the CI finds it the day a
// release moves to it.
func TestChartMirrorShareCopiesAVersionStagedAhead(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest+
		"\nkarpenter-crd 1.16.0 "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err != nil {
		t.Fatalf("chart-mirror.sh share: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); !strings.Contains(string(data), shareMirror+"/karpenter-crd:1.16.0") {
		t.Errorf("the version staged ahead was not copied:\n%s", data)
	}
}

// lock writes nothing when a helmfile does not render its repositories: a lock without that
// helmfile's charts would let push refuse them, or a review approve their removal.
func TestChartMirrorLockWritesNothingWhenTheRepositoriesDoNotRender(t *testing.T) {
	bin, _ := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "helmfile", `case " $* " in
  *secrets.helmfile*" build "*) exit 1 ;;
  *" list "*) echo '[{"chart":"karpenter/karpenter-crd","version":"`+shareVersion+`"}]' ;;
  *" build "*) printf 'repositories:\n- name: karpenter\n  url: public.ecr.aws/karpenter\n  oci: true\n' ;;
esac
`)
	lock := filepath.Join(t.TempDir(), "preprod.charts.lock")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_LOCK=" + lock}, "lock")
	if err == nil || !strings.Contains(out, "helmfile exited 1") {
		t.Fatalf("a failed render must fail lock, got err %v:\n%s", err, out)
	}
	if _, statErr := os.Stat(lock); statErr == nil {
		t.Errorf("the lock was written after the render failed")
	}
}

// lateRegistry stubs oras as a registry that answers 404 to the first read of a manifest right
// after its push or its tag, then the manifest: GHCR did, and a copy that read the tag back at once failed
// after the push had landed (#1209). A copy to a tag tags the manifest; oras tag tags it later;
// the file "held" in bin makes the mirror hold the manifest, untagged, before the run.
func lateRegistry(t *testing.T, bin, calls string) {
	t.Helper()
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
state="`+bin+`"
case "$1" in
  login) cat >/dev/null ;;
  cp)
    touch "$state/held" "$state/fresh"
    case "${3##*/}" in *:*) touch "$state/tagged" ;; esac ;;
  tag) [ -f "$state/held" ] || { echo "not found" >&2; exit 1; }; touch "$state/tagged" "$state/fresh" ;;
  resolve)
    ref=""
    for a in "$@"; do ref=$a; done
    case "$ref" in
      public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`"; exit 0 ;;
    esac
    if [ -f "$state/fresh" ]; then rm -f "$state/fresh"; echo "Error response from registry: not found" >&2; exit 1; fi
    case "${ref##*/}" in
      *@*) [ -f "$state/held" ] || { echo "not found" >&2; exit 1; } ;;
      *) [ -f "$state/tagged" ] || { echo "not found" >&2; exit 1; } ;;
    esac
    echo "sha256:`+ociSourceDigest+`" ;;
esac
exit 0
`)
}

// A copy waits for the manifest it pushed to be readable by its digest, then tags it and waits
// for the tag to be readable too.
func TestChartMirrorShareWaitsForTheCopiedManifestBeforeItTagsIt(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	lateRegistry(t, bin, calls)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err != nil {
		t.Fatalf("a manifest readable a moment after its push must be copied: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	text := string(data)
	digestRef := shareMirror + "/karpenter-crd@sha256:" + ociSourceDigest
	copied := strings.Index(text, "oras cp public.ecr.aws/karpenter/karpenter-crd@sha256:"+ociSourceDigest+" "+shareMirror+"/karpenter-crd\n")
	tagged := strings.Index(text, "oras tag "+digestRef+" "+shareVersion)
	if copied < 0 || tagged < 0 || tagged < copied {
		t.Errorf("the chart must be copied by its digest, untagged, then tagged (copy at %d, tag at %d):\n%s", copied, tagged, text)
	}
}

// A run that failed after the push leaves the manifest in the mirror without its tag: the next
// run tags it and copies nothing.
func TestChartMirrorShareTagsAManifestAFailedRunLeftUntagged(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	lateRegistry(t, bin, calls)
	if err := os.WriteFile(filepath.Join(bin, "held"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err != nil {
		t.Fatalf("chart-mirror.sh share: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	if strings.Contains(string(data), "oras cp") {
		t.Errorf("a manifest the mirror held was copied again:\n%s", data)
	}
	if !strings.Contains(string(data), "oras tag "+shareMirror+"/karpenter-crd@sha256:"+ociSourceDigest+" "+shareVersion) {
		t.Errorf("the manifest left untagged was not tagged:\n%s", data)
	}
}

// The wait has a deadline: a manifest that never becomes readable fails the run, by name.
func TestChartMirrorShareFailsWhenTheCopiedManifestNeverAppears(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
case "$1" in
  login) cat >/dev/null ;;
  resolve)
    ref=""
    for a in "$@"; do ref=$a; done
    case "$ref" in public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`"; exit 0 ;; esac
    echo "not found" >&2; exit 1 ;;
  manifest) echo "not found" >&2; exit 1 ;;
esac
exit 0
`)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock, "CHART_MIRROR_READ_DEADLINE=2"), "share")
	if err == nil || !strings.Contains(out, "karpenter-crd "+shareVersion) || !strings.Contains(out, "2 s") {
		t.Fatalf("a manifest never readable must fail the run and name the chart and the deadline, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "oras tag") {
		t.Errorf("a manifest never read back was tagged:\n%s", data)
	}
}

// A read that hangs counts against the deadline too.
func TestChartMirrorShareDeadlineCoversAHangingRead(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
case "$1" in
  login) cat >/dev/null ;;
  cp) touch "`+bin+`/copied" ;;
  resolve)
    ref=""
    for a in "$@"; do ref=$a; done
    case "$ref" in public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`"; exit 0 ;; esac
    [ -f "`+bin+`/copied" ] || { echo "not found" >&2; exit 1; }
    exec /bin/sleep 60 ;;
esac
exit 0
`)
	writeStub(t, bin, "sleep", `echo "sleep $*" >>"`+calls+`"; exec /bin/sleep "$@"`)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	start := time.Now()
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock, "CHART_MIRROR_READ_DEADLINE=2"), "share")
	if err == nil || !strings.Contains(out, "2 s") {
		t.Fatalf("a read that hangs past the deadline must fail the run, got err %v:\n%s", err, out)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("the run took %s with a deadline of 2 s", took)
	}
	// The read used up the deadline: no pause comes after it.
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "sleep ") {
		t.Errorf("the wait paused after its deadline was used up:\n%s", data)
	}
}

// The read of the tag is the one the copy checks: a registry that answers it once and then
// forgets it for a moment does not fail the run.
func TestChartMirrorShareChecksTheTagItWaitedFor(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
state="`+bin+`"
case "$1" in
  login) cat >/dev/null ;;
  cp) touch "$state/held" ;;
  tag) touch "$state/tagged" ;;
  resolve)
    ref=""
    for a in "$@"; do ref=$a; done
    case "$ref" in public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`"; exit 0 ;; esac
    case "${ref##*/}" in
      *@*) [ -f "$state/held" ] || { echo "not found" >&2; exit 1; } ;;
      *)
        [ -f "$state/tagged" ] || { echo "not found" >&2; exit 1; }
        if [ -f "$state/read" ]; then echo "Error response from registry: not found" >&2; exit 1; fi
        touch "$state/read" ;;
    esac
    echo "sha256:`+ociSourceDigest+`" ;;
esac
exit 0
`)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err != nil {
		t.Fatalf("a tag read once must be the one checked: %v\n%s", err, out)
	}
}

// oras resolves a manifest with a HEAD request and tags it after a GET: a registry may answer
// the one and not yet the other. The copy waits until the manifest can be fetched before it
// tags it.
func TestChartMirrorShareWaitsUntilTheManifestCanBeFetched(t *testing.T) {
	bin, calls := shareHarness(t, "the reviewed package")
	writeStub(t, bin, "oras", `echo "oras $*" >>"`+calls+`"
state="`+bin+`"
case "$1" in
  login) cat >/dev/null ;;
  cp) touch "$state/held" "$state/unfetched" ;;
  manifest)
    if [ -f "$state/unfetched" ]; then rm -f "$state/unfetched"; echo "Error response from registry: not found" >&2; exit 1; fi
    [ -f "$state/held" ] || { echo "not found" >&2; exit 1; } ;;
  tag)
    if [ -f "$state/unfetched" ]; then echo "Error response from registry: not found" >&2; exit 1; fi
    touch "$state/tagged" ;;
  resolve)
    ref=""
    for a in "$@"; do ref=$a; done
    case "$ref" in public.ecr.aws/*) echo "sha256:`+ociSourceDigest+`"; exit 0 ;; esac
    case "${ref##*/}" in
      *@*) [ -f "$state/held" ] || { echo "not found" >&2; exit 1; } ;;
      *) [ -f "$state/tagged" ] || { echo "not found" >&2; exit 1; } ;;
    esac
    echo "sha256:`+ociSourceDigest+`" ;;
esac
exit 0
`)
	lock := writeChartLock(t, "karpenter-crd "+shareVersion+" "+sha256Hex([]byte("the reviewed package"))+" sha256:"+ociSourceDigest)
	out, err := runChartMirror(t, bin, append(shareEnv, "CHART_MIRROR_LOCK="+lock), "share")
	if err != nil {
		t.Fatalf("a manifest fetchable a moment after its push must be tagged: %v\n%s", err, out)
	}
}
