// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const kubernetesVersionFile = "infra/kubernetes/version.conf"

// kubernetesVersion reads the KEY=value lines of infra/kubernetes/version.conf.
func kubernetesVersion(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(filepath.Join(repoRoot(), kubernetesVersionFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	values := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: %q is not a KEY=value line", kubernetesVersionFile, line)
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return values
}

// minorOf is the minor of a Kubernetes version such as 1.37, 1.37.0 or v1.37.4.
func minorOf(version string) int {
	m := regexp.MustCompile(`^v?1\.(\d+)(\.\d+)?$`).FindStringSubmatch(version)
	if m == nil {
		return -1
	}
	minor, _ := strconv.Atoi(m[1])
	return minor
}

// Every value of the source names one minor, KUBERNETES_MINOR, and the kubectl every
// environment installs (infra/tools/tools.lock) supports it: kubectl allows one minor of skew.
func TestTheKubernetesVersionSourceNamesOneMinor(t *testing.T) {
	v := kubernetesVersion(t)
	minor := minorOf(v["KUBERNETES_MINOR"])
	if minor < 0 || strings.Count(v["KUBERNETES_MINOR"], ".") != 1 {
		t.Fatalf("KUBERNETES_MINOR = %q, want a minor such as 1.37", v["KUBERNETES_MINOR"])
	}
	node := regexp.MustCompile(`^kindest/node:(v1\.\d+\.\d+)@sha256:[0-9a-f]{64}$`).FindStringSubmatch(v["KIND_NODE_IMAGE"])
	if node == nil {
		t.Errorf("KIND_NODE_IMAGE = %q, want kindest/node:<version>@sha256:<digest>", v["KIND_NODE_IMAGE"])
	} else if got := minorOf(node[1]); got != minor {
		t.Errorf("KIND_NODE_IMAGE runs 1.%d, KUBERNETES_MINOR is 1.%d", got, minor)
	}
	if strings.Count(v["ENVTEST_K8S_VERSION"], ".") != 2 || minorOf(v["ENVTEST_K8S_VERSION"]) != minor {
		t.Errorf("ENVTEST_K8S_VERSION = %q, want a 1.%d patch release", v["ENVTEST_K8S_VERSION"], minor)
	}
	if !regexp.MustCompile(`^[0-9a-f]{128}$`).MatchString(v["ENVTEST_ARCHIVE_SHA512"]) {
		t.Errorf("ENVTEST_ARCHIVE_SHA512 = %q, want the SHA-512 of the linux/amd64 archive", v["ENVTEST_ARCHIVE_SHA512"])
	}
	kubectl := regexp.MustCompile(`(?m)^kubectl\t(v1\.\d+\.\d+)\t`).FindStringSubmatch(readRepoFile(t, "infra", "tools", "tools.lock"))
	if kubectl == nil {
		t.Fatal("infra/tools/tools.lock has no kubectl")
	}
	if skew := minorOf(kubectl[1]) - minor; skew < -1 || skew > 1 {
		t.Errorf("the kubectl of infra/tools/tools.lock is %s, %d minors from KUBERNETES_MINOR 1.%d; kubectl supports one", kubectl[1], skew, minor)
	}
}

// The kind cell, envtest in CI and in the heavy-job image, and the cluster checks of staging and
// preprod read the source; none keeps a version of its own.
func TestEveryKubernetesVersionReaderReadsTheSource(t *testing.T) {
	kindConfig := readRepoFile(t, "infra", "tests", "kind", "operator-apply", "kind.yaml")
	if regexp.MustCompile(`(?m)^\s*image:`).MatchString(kindConfig) {
		t.Error("infra/tests/kind/operator-apply/kind.yaml names a node image; install.sh passes KIND_NODE_IMAGE")
	}
	kindInstall := readRepoFile(t, "infra", "tests", "kind", "operator-apply", "install.sh")
	if !strings.Contains(kindInstall, kubernetesVersionFile) || !strings.Contains(kindInstall, `--image "$KIND_NODE_IMAGE"`) {
		t.Error(`infra/tests/kind/operator-apply/install.sh does not create the cluster with --image "$KIND_NODE_IMAGE" from ` + kubernetesVersionFile)
	}
	if _, err := os.Stat(filepath.Join(repoRoot(), "infra", "tests", "kind", "operator-apply", "kubectl.lock")); err == nil {
		t.Error("the kind cell keeps a kubectl of its own (operator-apply/kubectl.lock); the one of infra/tools/tools.lock supports KUBERNETES_MINOR")
	}
	if strings.Contains(readRepoFile(t, ".github", "workflows", "operator-apply-kind.yml"), "kubectl.lock") {
		t.Error("operator-apply-kind.yml installs a kubectl from outside infra/tools/tools.lock")
	}

	job := ciJobs(t, "ci.yml")["envtest-cache"]
	env := ciJobEnv(t, "ci.yml", "envtest-cache")
	for _, name := range []string{"ENVTEST_K8S_VERSION", "ENVTEST_ARCHIVE_SHA512"} {
		if env[name] != "" {
			t.Errorf("ci.yml's envtest-cache job sets %s=%q; it reads %s", name, env[name], kubernetesVersionFile)
		}
	}
	readsSource := false
	for _, step := range job.Steps {
		if step.ID == "pins" && strings.Contains(step.Run, ". loop-runtime/"+kubernetesVersionFile) {
			readsSource = true
		}
	}
	if !readsSource {
		t.Errorf("the pins step of ci.yml's envtest-cache job does not source loop-runtime/%s", kubernetesVersionFile)
	}

	dockerfile := readRepoFile(t, "infra", "images", "heavy-job", "Dockerfile")
	if regexp.MustCompile(`(?m)^ARG ENVTEST_`).MatchString(dockerfile) {
		t.Error("the heavy-job Dockerfile pins envtest by ARG; it reads " + kubernetesVersionFile)
	}
	if !strings.Contains(dockerfile, "COPY "+kubernetesVersionFile+" ") {
		t.Error("the heavy-job Dockerfile does not copy " + kubernetesVersionFile)
	}

	staging := readRepoFile(t, "taskfiles", "staging.yml")
	for _, own := range []string{"STAGING_KUBERNETES_VERSION", "KUBECTL_VERSION", "STAGING_KUBECTL_EXCEPTION"} {
		if strings.Contains(staging, own) {
			t.Errorf("taskfiles/staging.yml keeps %s; the clusters' minor is in %s and kubectl in infra/tools/tools.lock", own, kubernetesVersionFile)
		}
	}
	if !strings.Contains(staging, "bash infra/tools/cluster-version-check.sh core build cell-0 cell-1 secrets") {
		t.Error("the staging deploy does not check that every staging cluster runs KUBERNETES_MINOR")
	}
	if !strings.Contains(readRepoFile(t, "infra", "preprod", "preflight.sh"), `bash infra/tools/cluster-version-check.sh "${clusters[@]}"`) {
		t.Error("the preprod preflight does not check that the clusters of the phase run KUBERNETES_MINOR")
	}
	if !strings.Contains(readRepoFile(t, "infra", "tools", "cluster-version-check.sh"), kubernetesVersionFile) {
		t.Error("infra/tools/cluster-version-check.sh does not read " + kubernetesVersionFile)
	}
}

// No other file of the repository pins a kind node image or an envtest archive: a second pin
// is how the two drifted three minors apart (#1478).
func TestNoFileOutsideTheSourcePinsAKindNodeOrEnvtest(t *testing.T) {
	root := repoRoot()
	pin := regexp.MustCompile(`kindest/node:v1\.\d+|ENVTEST_K8S_VERSION[:=] *"?1\.\d+|envtest-v1\.\d+\.\d+-linux`)
	for _, dir := range []string{".github", "taskfiles", "infra", "charts", "operators", "api"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				switch d.Name() {
				case "testdata", "node_modules", ".git":
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			if rel == filepath.FromSlash(kubernetesVersionFile) || strings.HasSuffix(rel, "_test.go") || strings.HasSuffix(rel, ".md") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			for _, found := range pin.FindAll(data, -1) {
				t.Errorf("%s pins %q; the version lives in %s", rel, found, kubernetesVersionFile)
			}
			return nil
		})
	}
}
