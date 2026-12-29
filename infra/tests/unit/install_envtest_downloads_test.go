// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func installEnvtestKeeping(t *testing.T, base, sum, archive, dest, downloads string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "install-envtest.sh"), envtestVersion, sum, archive, dest) //nolint:gosec // G204: the script of this repository
	cmd.Env = append(os.Environ(), "ENVTEST_RELEASES_URL="+base, "INSTALL_TOOLS_DOWNLOADS="+downloads)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// install-envtest.sh keeps the archive it checked in INSTALL_TOOLS_DOWNLOADS, under its sha512,
// as install-tools.sh keeps its downloads: the heavy-job image build reads that directory from
// the Actions cache, so a release host answering 502 does not fail it (#1883, run 52463930281).
func TestInstallEnvtestInstallsFromAKeptArchiveWithoutTheReleaseHost(t *testing.T) {
	archive := fullEnvtestArchive(t)
	sum := sha512Hex(archive)
	base, requests := envtestReleases(t, archive, 0)
	dir := t.TempDir()
	downloads := filepath.Join(dir, "downloads")

	if out, err := installEnvtestKeeping(t, base, sum, filepath.Join(dir, "first", "envtest.tar.gz"), filepath.Join(dir, "first-bin"), downloads); err != nil {
		t.Fatalf("the first install: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(downloads, sum)); err != nil || string(got) != string(archive) {
		t.Fatalf("the downloads do not keep the checked archive under its sha512: %d bytes, %v", len(got), err)
	}
	down, _ := envtestReleases(t, nil, http.StatusBadGateway)
	dest := filepath.Join(dir, "second-bin")
	if out, err := installEnvtestKeeping(t, down, sum, filepath.Join(dir, "second", "envtest.tar.gz"), dest, downloads); err != nil {
		t.Fatalf("the install from the kept archive, with the release host answering 502: %v\n%s", err, out)
	}
	if requests.Load() != 1 {
		t.Errorf("the release host was asked %d times, want once", requests.Load())
	}
	if _, err := os.Stat(filepath.Join(dest, "kube-apiserver")); err != nil {
		t.Errorf("the install from the kept archive installed no kube-apiserver: %v", err)
	}
}

// A kept archive that is not the pinned one stops the install and names the kept file.
func TestInstallEnvtestRefusesAKeptArchiveWithAnotherSha512(t *testing.T) {
	archive := fullEnvtestArchive(t)
	sum := sha512Hex(archive)
	downloads := t.TempDir()
	if err := os.WriteFile(filepath.Join(downloads, sum), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	down, _ := envtestReleases(t, nil, http.StatusBadGateway)
	dir := t.TempDir()
	dest := filepath.Join(dir, "bin")
	out, err := installEnvtestKeeping(t, down, sum, filepath.Join(dir, "a", "envtest.tar.gz"), dest, downloads)
	if err == nil {
		t.Fatalf("install-envtest installed a kept archive with another sha512:\n%s", out)
	}
	if !strings.Contains(out, "sha512") || !strings.Contains(out, filepath.Join(downloads, sum)) {
		t.Errorf("the failure must name the hash and the kept archive, got:\n%s", out)
	}
	if _, err := os.Stat(dest); err == nil {
		t.Error("installed binaries from an archive that failed its check")
	}
}
