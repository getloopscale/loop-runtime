// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"
)

// infra/tools/install-envtest.sh installs the envtest binaries (etcd, kube-apiserver and
// kubectl) of one Kubernetes version from the release archive, checked against a SHA-512 the
// repository pins. ci.yml's envtest-cache job hands the archive to the envtest jobs, and
// the heavy-job image installs it at build time: neither reads the remote envtest index.

const envtestVersion = "1.34.1"

func envtestArchive(t *testing.T, members ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range members {
		body := []byte("#!/bin/sh\necho " + filepath.Base(name) + "\n")
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fullEnvtestArchive(t *testing.T) []byte {
	return envtestArchive(t, "controller-tools/envtest/etcd", "controller-tools/envtest/kube-apiserver", "controller-tools/envtest/kubectl")
}

func sha512Hex(b []byte) string {
	sum := sha512.Sum512(b)
	return hex.EncodeToString(sum[:])
}

// envtestReleases serves archive at the path of the release of envtestVersion, or answers
// status to every request. It counts the requests.
func envtestReleases(t *testing.T, archive []byte, status int) (base string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	want := "/envtest-v" + envtestVersion + "/envtest-v" + envtestVersion + "-linux-amd64.tar.gz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if r.URL.Path != want {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, requests
}

func installEnvtest(t *testing.T, base, sum, archive, dest string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "install-envtest.sh"), envtestVersion, sum, archive, dest) //nolint:gosec // G204: the script of this repository
	cmd.Env = append(os.Environ(), "ENVTEST_RELEASES_URL="+base)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallEnvtestInstallsTheBinariesOfThePinnedArchive(t *testing.T) {
	archive := fullEnvtestArchive(t)
	base, requests := envtestReleases(t, archive, 0)
	dir := t.TempDir()
	cached, dest := filepath.Join(dir, "cache", "envtest.tar.gz"), filepath.Join(dir, "envtest")

	out, err := installEnvtest(t, base, sha512Hex(archive), cached, dest)
	if err != nil {
		t.Fatalf("install-envtest: %v\n%s", err, out)
	}
	for _, name := range []string{"etcd", "kube-apiserver", "kubectl"} {
		if got, err := exec.Command(filepath.Join(dest, name)).Output(); err != nil || strings.TrimSpace(string(got)) != name { //nolint:gosec // G204: a binary the test wrote
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if kept, err := os.ReadFile(cached); err != nil || !bytes.Equal(kept, archive) { //nolint:gosec // G304: a path of the test
		t.Errorf("the archive is not kept at %s for the cache: %v", cached, err)
	}
	if requests.Load() != 1 {
		t.Errorf("%d requests, want 1", requests.Load())
	}
}

// A run that restored the archive from the cache asks the release host nothing: an outage
// of the host does not fail it.
func TestInstallEnvtestFromTheCachedArchiveAsksTheReleaseHostNothing(t *testing.T) {
	archive := fullEnvtestArchive(t)
	base, requests := envtestReleases(t, nil, http.StatusServiceUnavailable)
	dir := t.TempDir()
	cached := filepath.Join(dir, "envtest.tar.gz")
	if err := os.WriteFile(cached, archive, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := installEnvtest(t, base, sha512Hex(archive), cached, filepath.Join(dir, "envtest"))
	if err != nil {
		t.Fatalf("install-envtest: %v\n%s", err, out)
	}
	if requests.Load() != 0 {
		t.Errorf("%d requests to the release host, want none", requests.Load())
	}
}

// A failed download is one request and a clear error, never a retry.
func TestInstallEnvtestFailsOnceAndClearlyWhenTheDownloadFails(t *testing.T) {
	base, requests := envtestReleases(t, nil, http.StatusServiceUnavailable)
	dir := t.TempDir()
	cached, dest := filepath.Join(dir, "envtest.tar.gz"), filepath.Join(dir, "envtest")

	out, err := installEnvtest(t, base, sha512Hex(fullEnvtestArchive(t)), cached, dest)
	if err == nil {
		t.Fatalf("install-envtest succeeded with the release host answering 503:\n%s", out)
	}
	if !strings.Contains(out, "cannot download "+base+"/envtest-v"+envtestVersion+"/") || !strings.Contains(out, "503") {
		t.Errorf("the error does not name the URL and the status:\n%s", out)
	}
	if requests.Load() != 1 {
		t.Errorf("%d requests, want 1: a failed download is not retried", requests.Load())
	}
	for _, path := range []string{cached, dest} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s exists after a failed download", path)
		}
	}
}

// An archive with another SHA-512, downloaded or restored, installs nothing and is removed,
// so a bad copy is not kept.
func TestInstallEnvtestRefusesAnArchiveWithAnotherSha512(t *testing.T) {
	archive := fullEnvtestArchive(t)
	for _, restored := range []bool{false, true} {
		base, _ := envtestReleases(t, archive, 0)
		dir := t.TempDir()
		cached, dest := filepath.Join(dir, "envtest.tar.gz"), filepath.Join(dir, "envtest")
		if restored {
			if err := os.WriteFile(cached, archive, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := installEnvtest(t, base, strings.Repeat("0", 128), cached, dest)
		if err == nil || !strings.Contains(out, "sha512") {
			t.Fatalf("restored %v: err %v, want a sha512 refusal:\n%s", restored, err, out)
		}
		for _, path := range []string{cached, dest} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("restored %v: %s exists after the refusal", restored, path)
			}
		}
	}
}

// An archive without one of the binaries installs none of them.
func TestInstallEnvtestRefusesAnArchiveWithoutABinary(t *testing.T) {
	archive := envtestArchive(t, "controller-tools/envtest/etcd", "controller-tools/envtest/kubectl")
	base, _ := envtestReleases(t, archive, 0)
	dir := t.TempDir()

	dest := filepath.Join(dir, "envtest")
	out, err := installEnvtest(t, base, sha512Hex(archive), filepath.Join(dir, "envtest.tar.gz"), dest)
	if err == nil || !strings.Contains(out, "has no controller-tools/envtest/kube-apiserver") {
		t.Fatalf("err %v, want a refusal naming kube-apiserver:\n%s", err, out)
	}
	// Nothing is installed: half an envtest would start etcd and then fail on the API server.
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("%s exists after the refusal", dest)
	}
}

// In restore-only mode, a missing archive is an error and no request: the shards of CI take
// the archive the envtest-cache job saved, and never download it themselves.
func TestInstallEnvtestInRestoreOnlyModeNeverDownloads(t *testing.T) {
	archive := fullEnvtestArchive(t)
	base, requests := envtestReleases(t, archive, 0)
	dir := t.TempDir()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "install-envtest.sh"), envtestVersion, sha512Hex(archive), filepath.Join(dir, "envtest.tar.gz"), filepath.Join(dir, "envtest")) //nolint:gosec // G204: the script of this repository
	cmd.Env = append(os.Environ(), "ENVTEST_RELEASES_URL="+base, "ENVTEST_DOWNLOAD=never")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "ENVTEST_DOWNLOAD=never") {
		t.Fatalf("err %v, want a refusal naming ENVTEST_DOWNLOAD=never:\n%s", err, out)
	}
	if requests.Load() != 0 {
		t.Errorf("%d requests to the release host, want none", requests.Load())
	}
}

const envtestArchivePath = "${{ runner.temp }}/envtest-archive/envtest.tar.gz"

// One job, envtest-cache, downloads the pinned archive and checks its SHA-512, and hands it to
// the envtest jobs of its run as an artifact. The Actions cache only spares the download: it
// is evicted when the repository passes its size limit, so a shard that read the archive from
// it failed between the save and the restore (#1678's merge group, run 52126713050). It runs
// on every event with no secret, so a fork's pull request has it too. A network failure fails
// this one job, with the URL and the status, not every shard.
func TestEnvtestCacheJobDownloadsAndChecksThePinnedArchiveOnce(t *testing.T) {
	job, ok := ciJobs(t, "ci.yml")["envtest-cache"]
	if !ok {
		t.Fatal("ci.yml has no envtest-cache job")
	}
	if job.If != "github.event.pull_request.draft != true" || job.Needs != nil {
		t.Errorf("envtest-cache must run on every event but a draft pull request: if %q, needs %v", job.If, job.Needs)
	}
	env := ciJobEnv(t, "ci.yml", "envtest-cache")
	if !regexp.MustCompile(`^1\.\d+\.\d+$`).MatchString(env["ENVTEST_K8S_VERSION"]) {
		t.Errorf("ENVTEST_K8S_VERSION = %q, want a Kubernetes version", env["ENVTEST_K8S_VERSION"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{128}$`).MatchString(env["ENVTEST_ARCHIVE_SHA512"]) {
		t.Errorf("ENVTEST_ARCHIVE_SHA512 = %q, want the SHA-512 of the linux/amd64 archive", env["ENVTEST_ARCHIVE_SHA512"])
	}
	for _, output := range []string{"version", "sha512", "key"} {
		if !strings.HasPrefix(job.Outputs[output], "${{ steps.pins.outputs.") {
			t.Errorf("envtest-cache output %s = %q, want it from the pins step", output, job.Outputs[output])
		}
	}
	cacheAt, installAt, uploadAt := -1, -1, -1
	for i, step := range job.Steps {
		if step.ID == "pins" && !strings.Contains(step.Run, `key=envtest-${ENVTEST_K8S_VERSION}-linux-amd64-${ENVTEST_ARCHIVE_SHA512}`) {
			t.Errorf("the pins step does not key the cache on the version and the SHA-512: %s", step.Run)
		}
		if strings.HasPrefix(step.Uses, "actions/cache/restore@") {
			if step.With["key"] == "${{ steps.pins.outputs.key }}" && step.With["path"] == envtestArchivePath {
				cacheAt = i
			}
		}
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
			uploadAt = i
			if step.With["name"] != envtestArtifact || step.With["path"] != envtestArchivePath ||
				step.With["if-no-files-found"] != "error" || step.With["retention-days"] != 1 {
				t.Errorf("envtest-cache uploads %v, want the archive as artifact %s, failing on no file, kept one day", step.With, envtestArtifact)
			}
		}
		if strings.Contains(step.Run, `bash loop-runtime/infra/tools/install-envtest.sh "${ENVTEST_K8S_VERSION}" "${ENVTEST_ARCHIVE_SHA512}" "${RUNNER_TEMP}/envtest-archive/envtest.tar.gz"`) {
			installAt = i
			if step.Env["ENVTEST_DOWNLOAD"] != "" {
				t.Errorf("envtest-cache sets ENVTEST_DOWNLOAD=%q: it is the one job that downloads", step.Env["ENVTEST_DOWNLOAD"])
			}
		}
	}
	if cacheAt < 0 || installAt < cacheAt || uploadAt < installAt {
		t.Errorf("envtest-cache must restore %s from the cache under the pins step's key, download and check it with install-envtest.sh, then upload it (restore at %d, install at %d, upload at %d)", envtestArchivePath, cacheAt, installAt, uploadAt)
	}
}

// The artifact envtest-cache uploads and every envtest job downloads.
const envtestArtifact = "envtest-archive"

// The jobs that fetch the envtest archive and save it to the Actions cache: ci.yml's, and the
// warmer that saves it again on main's ref, where a merge group reads it (cache-warm.yml).
var envtestArchiveSavers = map[string]bool{"ci.yml/envtest-cache": true, "cache-warm.yml/envtest": true}

// Every job of every workflow that installs envtest, other than the two savers, needs ci.yml's
// envtest-cache job, downloads the archive it uploaded, and installs it with downloads off. No
// step reads the remote envtest index.
func TestEveryEnvtestShardRestoresTheArchiveTheCacheJobSaved(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var shards int
	for _, file := range files {
		workflow := filepath.Base(file)
		for name, job := range ciJobs(t, workflow) {
			restored, installs := false, false
			for _, step := range job.Steps {
				for _, v := range step.Env {
					if strings.Contains(v, "envtest-releases.yaml") {
						t.Errorf("%s: job %s, step %q, pins the remote envtest index", workflow, name, step.Name)
					}
				}
				if strings.Contains(step.Run, "setup-envtest") || strings.Contains(step.Run, "envtest-releases.yaml") {
					t.Errorf("%s: job %s, step %q, reads the remote envtest index", workflow, name, step.Name)
				}
				if envtestArchiveSavers[workflow+"/"+name] {
					continue
				}
				if strings.HasPrefix(step.Uses, "actions/cache@") && strings.Contains(fmt.Sprint(step.With["path"]), "envtest-archive") {
					t.Errorf("%s: job %s, step %q, can download and save the envtest archive itself", workflow, name, step.Name)
				}
				if strings.HasPrefix(step.Uses, "actions/cache/restore@") && strings.Contains(fmt.Sprint(step.With["path"]), "envtest-archive") {
					t.Errorf("%s: job %s, step %q, reads the envtest archive from the Actions cache, which can evict it before this job starts", workflow, name, step.Name)
				}
				if strings.HasPrefix(step.Uses, "actions/download-artifact@") && step.With["name"] == envtestArtifact {
					restored = true
					if step.With["path"] != "${{ runner.temp }}/envtest-archive" {
						t.Errorf("%s: job %s downloads the envtest archive to %v, not where install-envtest.sh reads it", workflow, name, step.With["path"])
					}
				}
				if strings.Contains(step.Run, "install-envtest.sh") {
					installs = true
					if !restored {
						t.Errorf("%s: job %s, step %q, installs envtest before restoring the archive", workflow, name, step.Name)
					}
					if step.Env["ENVTEST_DOWNLOAD"] != "never" {
						t.Errorf("%s: job %s, step %q, installs envtest without ENVTEST_DOWNLOAD=never", workflow, name, step.Name)
					}
				}
			}
			if !installs {
				continue
			}
			shards++
			if workflow != "ci.yml" || !slices.Contains(toStrings(job.Needs), "envtest-cache") {
				t.Errorf("%s: job %s installs envtest and does not need ci.yml's envtest-cache job: %v", workflow, name, job.Needs)
			}
		}
	}
	if shards == 0 {
		t.Error("no job installs envtest: this test checked nothing")
	}
}

// The heavy-job image installs the same archive, by the same script and pins.
func TestHeavyJobImageInstallsTheEnvtestArchiveCIPins(t *testing.T) {
	dockerfile := readRepoFile(t, "infra", "images", "heavy-job", "Dockerfile")
	env := ciJobEnv(t, "ci.yml", "envtest-cache")
	for _, name := range []string{"ENVTEST_K8S_VERSION", "ENVTEST_ARCHIVE_SHA512"} {
		m := regexp.MustCompile(`(?m)^ARG ` + name + `=(\S+)$`).FindStringSubmatch(dockerfile)
		if m == nil || m[1] != env[name] {
			t.Errorf("the heavy-job Dockerfile pins %s to %v, ci.yml to %q", name, m, env[name])
		}
	}
	if strings.Contains(dockerfile, "setup-envtest") || strings.Contains(dockerfile, "envtest-releases.yaml") {
		t.Error("the heavy-job Dockerfile still reads the remote envtest index")
	}
	if !strings.Contains(dockerfile, "install-envtest.sh") {
		t.Error("the heavy-job Dockerfile does not install envtest with infra/tools/install-envtest.sh")
	}
}

func ciJobEnv(t *testing.T, workflow, job string) map[string]string {
	t.Helper()
	var wf struct {
		Jobs map[string]struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", workflow)), &wf); err != nil {
		t.Fatalf("%s: %v", workflow, err)
	}
	return wf.Jobs[job].Env
}
