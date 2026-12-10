// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The console images (loopconsole, loopconsole-dashboard) are private packages on GHCR.
// Staging's nodes try the forge registry first (infra/staging/registry-mirror.sh) and fall
// back to ghcr.io, where only the `ghcr-pull` Secret lets them in. A console build that is
// on GHCR and not on the forge, and every build once the mirror is gone, reaches the pods
// only through that Secret. These tests keep each link of that chain in place.

package unit

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// helmfileRelease returns the text of one release of a helmfile template, from its
// `- name:` line to the next release.
func helmfileRelease(t *testing.T, helmfile, name string) string {
	t.Helper()
	start := strings.Index(helmfile, "\n  - name: "+name+"\n")
	if start < 0 {
		t.Fatalf("the helmfile has no release %q", name)
	}
	body := helmfile[start+1:]
	if next := strings.Index(body[1:], "\n  - name: "); next >= 0 {
		body = body[:next+1]
	}
	return body
}

func TestStagingNamesTheSecretsManagerKeyOfTheGHCRPullCredential(t *testing.T) {
	var env struct {
		AWS struct {
			ImagePullSecret string `yaml:"imagePullSecret"`
		} `yaml:"aws"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")), &env); err != nil {
		t.Fatalf("parse staging.yaml: %v", err)
	}
	if env.AWS.ImagePullSecret == "" {
		t.Error("staging.yaml sets no aws.imagePullSecret: no ghcr-pull Secret is written and the private console images cannot be pulled from GHCR")
	}
}

func TestStagingWritesTheGHCRPullSecretWhereTheConsoleRuns(t *testing.T) {
	core := readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl")
	secrets := helmfileRelease(t, core, "aws-secrets-manager")
	if !strings.Contains(secrets, "imagePullSecret:") || !slices.Contains(pullSecretNamespaces(t, secrets), "loop-runtime-system") {
		t.Error("the aws-secrets-manager release does not write the ghcr-pull Secret into loop-runtime-system, the console's namespace")
	}
	for _, release := range []string{"loop-console", "loop-console-dashboard"} {
		if !strings.Contains(helmfileRelease(t, core, release), "namespace: loop-runtime-system") {
			t.Errorf("release %s left loop-runtime-system, where the ghcr-pull Secret is written", release)
		}
	}
}

func TestStagingConsoleReleasesPullWithTheGHCRPullSecret(t *testing.T) {
	overlay := readRepoFile(t, "infra", "helmfile", "values", "staging", "loop-console.yaml.gotmpl")
	if !strings.Contains(overlay, "imagePullSecrets:\n  - name: ghcr-pull") {
		t.Error("values/staging/loop-console.yaml.gotmpl does not list the ghcr-pull Secret: loopconsole cannot be pulled from GHCR")
	}
	dashboard := helmfileRelease(t, readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl"), "loop-console-dashboard")
	if !strings.Contains(dashboard, "- name: ghcr-pull") {
		t.Error("the loop-console-dashboard release does not list the ghcr-pull Secret: loopconsole-dashboard cannot be pulled from GHCR")
	}
}
