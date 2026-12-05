// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

var externalSecretsRelease = regexp.MustCompile(`chart: external-secrets/external-secrets\s+version: (\d+)\.(\d+)\.(\d+)`)

// Every cluster runs the same External Secrets, and one that serves external-secrets.io/v1:
// from 0.17 the operator stops serving v1beta1, so the manifests move to v1 while 0.16
// serves both (#347).
func TestEveryClusterRunsOneExternalSecretsThatServesV1(t *testing.T) {
	var first string
	for _, cluster := range []string{"core", "build", "cell"} {
		file := filepath.Join(repoRoot(), "infra/helmfile", cluster+".helmfile.yaml.gotmpl")
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		m := externalSecretsRelease.FindSubmatch(data)
		if m == nil {
			t.Fatalf("%s installs no external-secrets/external-secrets release with a pinned version", file)
		}
		version := string(m[1]) + "." + string(m[2]) + "." + string(m[3])
		if first == "" {
			first = version
		} else if version != first {
			t.Errorf("%s pins External Secrets %s, another cluster %s", cluster, version, first)
		}
		major, _ := strconv.Atoi(string(m[1]))
		minor, _ := strconv.Atoi(string(m[2]))
		if major == 0 && minor < 16 {
			t.Errorf("%s pins External Secrets %s, which does not serve external-secrets.io/v1", cluster, version)
		}
		// #56: the ECR token generator of 0.16 ignores a custom endpoint, so a cell on the
		// emulator could not mint the registry credential the signature check reads with.
		// 0.18 reads AWS_ECR_ENDPOINT.
		if major == 0 && minor < 18 {
			t.Errorf("%s pins External Secrets %s; the ECR token generator honors AWS_ECR_ENDPOINT from 0.18", cluster, version)
		}
	}
}
