// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"strings"
	"testing"
)

// Staging's mirror takes the versions preprod's lock records ahead of the helmfiles too, so a
// release that moves to one finds it in the mirror on its first build (CI renders the staging
// helmfiles from that mirror) and on staging's first deploy of it.
var stagingPushEnv = []string{"CHART_MIRROR_ENV=staging", "CHART_MIRROR=ghcr.io/example/charts", "CHART_MIRROR_USERNAME=ci", "CHART_MIRROR_TOKEN=unused"}

func TestChartMirrorStagingPushCopiesAVersionThePreprodLockStagesAhead(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "the reviewed package")
	sum := sha256Hex([]byte("the reviewed package"))
	lock := writeChartLock(t, "cert-manager v1.15.3 "+sum+"\ncert-manager v1.16.0 "+sum)
	out, err := runChartMirror(t, bin, append(stagingPushEnv, "CHART_MIRROR_AHEAD_LOCK="+lock), "push")
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	if !strings.Contains(string(data), "helm pull cert-manager --repo https://charts.jetstack.io --version v1.16.0") {
		t.Errorf("the version the lock stages ahead was not pulled:\n%s", data)
	}
	if n := strings.Count(string(data), "helm push"); n != 2 {
		t.Errorf("%d pushes, want the installed version and the one staged ahead:\n%s", n, data)
	}
}

// A version staged ahead is checked against the sha256 the lock records, on staging as on
// preprod: a tag moved upstream must not reach the mirror.
func TestChartMirrorStagingPushRefusesAnAheadPackageTheLockDoesNotRecord(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "moved upstream")
	lock := writeChartLock(t, "cert-manager v1.16.0 "+sha256Hex([]byte("the reviewed package")))
	out, err := runChartMirror(t, bin, append(stagingPushEnv, "CHART_MIRROR_AHEAD_LOCK="+lock), "push")
	if err == nil || !strings.Contains(out, "cert-manager v1.16.0") {
		t.Fatalf("a staged package with another sha256 must fail and be named, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "--version v1.16.0") && strings.Count(string(data), "helm push") > 1 {
		t.Errorf("the moved package was pushed:\n%s", data)
	}
}

// Preprod installs charts staging does not; their lock lines are not staging's to copy.
func TestChartMirrorStagingPushSkipsALockedChartStagingDoesNotInstall(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "the reviewed package")
	sum := sha256Hex([]byte("the reviewed package"))
	lock := writeChartLock(t, "cert-manager v1.15.3 "+sum+"\nloopsandbox 0.5.0 "+sum)
	out, err := runChartMirror(t, bin, append(stagingPushEnv, "CHART_MIRROR_AHEAD_LOCK="+lock), "push")
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "loopsandbox") {
		t.Errorf("a chart staging does not install was copied:\n%s", data)
	}
}
