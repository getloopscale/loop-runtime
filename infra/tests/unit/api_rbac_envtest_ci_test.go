// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The API's RBAC on the core cluster is proved by an envtest package behind the envtest
// build tag (api/internal/k8s/apirbac, #1374), which `go test ./api/...` does not run. The
// api shard of ci.yml's go job runs it, on the archive the envtest-cache job saves
// (install_envtest_test.go checks how every shard restores it).
func TestGoJobRunsTheAPIRBACEnvtestOnTheOperatorAdmissionRelease(t *testing.T) {
	assertAPIShardRunsEnvtest(t, "./api/internal/k8s/apirbac/")
}

// The Tenant CR's cell through signup, an admin pin and a project create is proved on an
// API server with the platform's CRDs (api/internal/k8s/tenancy, behind the envtest tag),
// which `go test ./api/...` does not run either.
func TestGoJobRunsTheTenantCellEnvtest(t *testing.T) {
	assertAPIShardRunsEnvtest(t, "./api/internal/k8s/tenancy/")
}

// assertAPIShardRunsEnvtest fails unless a step of the api shard of ci.yml's go job installs
// the envtest binaries and one runs go test -tags envtest on pkg.
func assertAPIShardRunsEnvtest(t *testing.T, pkg string) {
	t.Helper()
	var wf struct {
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []ciStep          `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	var installs, runs bool
	for _, step := range wf.Jobs["go"].Steps {
		if step.If != "matrix.shard == 'api'" {
			continue
		}
		if strings.Contains(step.Run, "KUBEBUILDER_ASSETS=") {
			installs = true
		}
		for _, line := range executedLines(step.Run) {
			if strings.HasPrefix(line, "go test ") && strings.Contains(line, "-tags envtest") &&
				strings.Contains(line, pkg) {
				runs = true
			}
		}
	}
	if !installs {
		t.Error("no step of the api shard installs the envtest binaries")
	}
	if !runs {
		t.Errorf("no step of the api shard runs go test -tags envtest %s", pkg)
	}
}
