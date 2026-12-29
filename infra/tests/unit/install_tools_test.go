// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// infra/tools/install-tools.sh installs the tools of infra/tools/tools.lock: the staging host,
// the preprod runner's machine image and the install all take them from there, so the
// versions cannot drift apart (#647).

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func tarGz(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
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
	return buf.Bytes()
}

// awsZip is the AWS CLI's archive in miniature: aws/install, which links aws into --bin-dir.
func awsZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "aws/install", Method: zip.Deflate}
	h.SetMode(0o755)
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(`#!/bin/sh
while [ $# -gt 0 ]; do case "$1" in --install-dir) dir=$2; shift ;; --bin-dir) bin=$2; shift ;; esac; shift; done
mkdir -p "$dir" "$bin" && printf '#!/bin/sh\necho aws-cli/fake\n' > "$dir/aws" && chmod 755 "$dir/aws" && ln -sf "$dir/aws" "$bin/aws"
`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// toolsServer serves the given files over HTTPS; the returned environment makes curl trust it.
func toolsServer(t *testing.T, files map[string][]byte) (base string, env []string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	return srv.URL, []string{"CURL_CA_BUNDLE=" + ca}
}

func installTools(t *testing.T, lock string, env []string, platform string) (dest, output string, err error) {
	t.Helper()
	dir := t.TempDir()
	lockFile := filepath.Join(dir, "tools.lock")
	if err := os.WriteFile(lockFile, []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	dest = filepath.Join(dir, "bin")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "install-tools.sh"), lockFile, dest, platform)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return dest, string(out), err
}

func TestInstallToolsInstallsWhatTheLockPins(t *testing.T) {
	plain := []byte("#!/bin/sh\necho plain\n")
	helm := []byte("#!/bin/sh\necho helm\n")
	archive := tarGz(t, "linux-amd64/helm", helm)
	aws := awsZip(t)
	base, env := toolsServer(t, map[string][]byte{"/plain": plain, "/helm.tgz": archive, "/aws.zip": aws})
	lock := strings.Join([]string{
		"# name\tversion\tplatform\tsha256\turl\tunpack",
		"plain\tv1.0.0\tlinux/amd64\t" + sha256Hex(plain) + "\t" + base + "/plain\t-",
		// The other platform's line is never downloaded, so its wrong hash does not matter.
		"plain\tv1.0.0\tlinux/arm64\t" + strings.Repeat("0", 64) + "\t" + base + "/missing\t-",
		"helm\tv3.0.0\tlinux/amd64\t" + sha256Hex(archive) + "\t" + base + "/helm.tgz\ttar.gz:linux-amd64/helm",
		"aws\t2.0.0\tlinux/amd64\t" + sha256Hex(aws) + "\t" + base + "/aws.zip\tzip:awscli",
		"",
	}, "\n")

	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err != nil {
		t.Fatalf("install-tools.sh: %v\n%s", err, out)
	}
	for name, want := range map[string]string{"plain": "plain", "helm": "helm", "aws": "aws-cli/fake"} {
		got, err := exec.Command(filepath.Join(dest, name)).CombinedOutput()
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s runs to %q, %v; want %q", name, got, err, want)
		}
	}
}

// A download whose hash differs stops everything: no tool of the lock is installed.
func TestInstallToolsRefusesADownloadWithAnotherSha256(t *testing.T) {
	good, bad := []byte("good"), []byte("tampered")
	base, env := toolsServer(t, map[string][]byte{"/good": good, "/bad": bad})
	lock := "good\t1.0.0\tlinux/amd64\t" + sha256Hex(good) + "\t" + base + "/good\t-\n" +
		"bad\t1.0.0\tlinux/amd64\t" + sha256Hex([]byte("original")) + "\t" + base + "/bad\t-\n"

	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err == nil {
		t.Fatalf("install-tools.sh installed a download with another sha256:\n%s", out)
	}
	if !strings.Contains(out, "bad 1.0.0") || !strings.Contains(out, "sha256") {
		t.Errorf("the failure must name the tool, its version and the hash, got:\n%s", out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) > 0 {
		t.Errorf("installed %d tools after a failed check", len(entries))
	}
}

func TestInstallToolsRefusesALockItCannotTrust(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, line := range map[string]string{
		"latest":           "kubectl\tlatest\tlinux/amd64\t" + sum + "\thttps://example.test/kubectl\t-",
		"plain HTTP":       "kubectl\tv1.0.0\tlinux/amd64\t" + sum + "\thttp://example.test/kubectl\t-",
		"short hash":       "kubectl\tv1.0.0\tlinux/amd64\tabc\thttps://example.test/kubectl\t-",
		"five fields":      "kubectl\tv1.0.0\tlinux/amd64\t" + sum + "\thttps://example.test/kubectl",
		"unknown unpack":   "kubectl\tv1.0.0\tlinux/amd64\t" + sum + "\thttps://example.test/kubectl\trar:x",
		"unknown platform": "kubectl\tv1.0.0\tdarwin/arm64\t" + sum + "\thttps://example.test/kubectl\t-",
		"twice":            "kubectl\tv1.0.0\tlinux/amd64\t" + sum + "\thttps://example.test/a\t-\nkubectl\tv1.0.1\tlinux/amd64\t" + sum + "\thttps://example.test/b\t-",
	} {
		t.Run(name, func(t *testing.T) {
			if _, out, err := installTools(t, line+"\n", nil, "linux/amd64"); err == nil {
				t.Errorf("install-tools.sh accepted the lock:\n%s", out)
			}
		})
	}
}

// The manifest the staging host, the runner's image and the install share: every tool, on
// both platforms, at a fixed version, over HTTPS, with its hash.
func TestToolsLockPinsEveryToolForBothPlatforms(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "tools.lock"))
	if err != nil {
		t.Fatal(err)
	}
	hash := regexp.MustCompile(`^[0-9a-f]{64}$`)
	seen := map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 6 {
			t.Errorf("line %d: %d fields, want 6", i+1, len(f))
			continue
		}
		name, version, platform, sum, url := f[0], f[1], f[2], f[3], f[4]
		// A source build (source-builds.lock) is pinned by digest, which carries no version.
		byDigest := strings.HasPrefix(url, "oci://ghcr.io/getloopscale/loopruntime-tools-"+name+"@sha256:")
		if !hash.MatchString(sum) || version == "latest" ||
			(!byDigest && (!strings.HasPrefix(url, "https://") || !strings.Contains(url, strings.TrimPrefix(version, "v")))) {
			t.Errorf("line %d: %q is not pinned (hash, https, a version the address carries)", i+1, line)
		}
		seen[name+" "+platform] = true
	}
	for _, name := range []string{"kubectl", "helm", "helmfile", "cosign", "yq", "jq", "aws"} {
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			if !seen[name+" "+platform] {
				t.Errorf("tools.lock has no %s for %s", name, platform)
			}
		}
	}
}

// The staging deploy installs on every commit: a destination that holds the lock's tools, as
// its mark says, is left alone without a download, and a changed lock installs again.
func TestInstallToolsSkipsADestinationThatHoldsTheLock(t *testing.T) {
	tool := []byte("#!/bin/sh\necho tool\n")
	served := map[string][]byte{"/tool": tool}
	base, env := toolsServer(t, served)
	dir := t.TempDir()
	lock, dest := filepath.Join(dir, "tools.lock"), filepath.Join(dir, "bin")
	write := func(version string) {
		line := "tool\t" + version + "\tlinux/amd64\t" + sha256Hex(tool) + "\t" + base + "/tool\t-\n"
		if err := os.WriteFile(lock, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func() (string, error) {
		cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "install-tools.sh"), lock, dest, "linux/amd64")
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	write("1.0.0")
	if out, err := run(); err != nil {
		t.Fatalf("first install: %v\n%s", err, out)
	}
	lockData, _ := os.ReadFile(lock)
	if mark, _ := os.ReadFile(filepath.Join(dest, "tools.lock.sha256")); strings.TrimSpace(string(mark)) != sha256Hex(lockData) {
		t.Errorf("mark = %q, want the lock's sha256 %s", mark, sha256Hex(lockData))
	}
	delete(served, "/tool")
	if out, err := run(); err != nil {
		t.Errorf("a destination that holds the lock downloaded again: %v\n%s", err, out)
	}
	write("1.0.1")
	if out, err := run(); err == nil {
		t.Errorf("a changed lock did not install again:\n%s", out)
	}
}

// Staging and preprod install the same tools: nothing outside infra/tools downloads one of the
// lock's tools by itself, and the staging host installs them with the lock's installer. The one
// exception is staging's kubectl while its clusters run a minor that the lock's kubectl does not
// support (#658); it must go once staging's declared Kubernetes version reaches 1.36.
func TestStagingAndPreprodTakeTheirToolsFromTheLock(t *testing.T) {
	root := repoRoot()
	staging, err := os.ReadFile(filepath.Join(root, "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	stagingText := string(staging)
	kubectlException := strings.Contains(stagingText, "STAGING_KUBECTL_EXCEPTION")
	if kubectlException {
		declared := regexp.MustCompile(`(?m)^\s*STAGING_KUBERNETES_VERSION:\s*"?1\.(\d+)"?\s*$`).FindStringSubmatch(stagingText)
		if declared == nil {
			t.Fatal("taskfiles/staging.yml keeps its own kubectl but declares no STAGING_KUBERNETES_VERSION")
		}
		if minor, _ := strconv.Atoi(declared[1]); minor >= 36 {
			t.Errorf("staging runs Kubernetes 1.%d, which the lock's kubectl supports: drop the kubectl exception of staging:host:tools (#658)", minor)
		}
	}
	ownDownload := regexp.MustCompile(`dl\.k8s\.io|get\.helm\.sh|helmfile/releases/download|sigstore/cosign/releases/download|mikefarah/yq/releases/download|jqlang/jq/releases|awscli\.amazonaws\.com`)
	for _, dir := range []string{"taskfiles", "infra", "scripts", "tools", ".github"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			if rel == filepath.Join("infra", "tools", "tools.lock") || strings.HasPrefix(rel, filepath.Join("infra", "tests")+string(filepath.Separator)) {
				return nil
			}
			switch filepath.Ext(path) {
			case ".sh", ".yml", ".yaml", ".gotmpl", "":
			default:
				if !strings.HasPrefix(filepath.Base(path), "Dockerfile") {
					return nil
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			for _, found := range ownDownload.FindAll(data, -1) {
				if kubectlException && rel == filepath.Join("taskfiles", "staging.yml") && string(found) == "dl.k8s.io" {
					continue
				}
				t.Errorf("%s downloads a tool of infra/tools/tools.lock by itself: %q", rel, found)
			}
			return nil
		})
	}
	if !strings.Contains(stagingText, "bash infra/tools/install-tools.sh") || !strings.Contains(stagingText, "infra/tools/tools.lock") {
		t.Error("staging:host:tools does not install the lock's tools with infra/tools/install-tools.sh")
	}
}

// The exception is only allowed while it is needed: the declared version must be a real one.
func TestStagingDeclaresTheKubernetesVersionItsClustersRun(t *testing.T) {
	staging, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*STAGING_KUBERNETES_VERSION:\s*"1\.\d+"\s*$`).Match(staging) {
		t.Fatal("taskfiles/staging.yml declares no STAGING_KUBERNETES_VERSION")
	}
	if !strings.Contains(string(staging), "infra/staging/cluster-version-check.sh") {
		t.Error("the staging deploy does not check that its clusters run STAGING_KUBERNETES_VERSION")
	}
}
