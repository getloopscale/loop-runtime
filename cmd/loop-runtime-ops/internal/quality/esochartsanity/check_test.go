// Hermetic tests for the esochartsanity gate.
// Migrated from bash test infra/tests/check-loop-runtime-external-secrets-chart-sanity_test.sh
// (M-Migrate2 2026-07-10 M16 T3.5 Wave 2).
package esochartsanity

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/helmrender"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

func TestCheck_ChartMissing_FAIL(t *testing.T) {
	root := t.TempDir()
	_, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrChartMissing) {
		t.Fatalf("expected ErrChartMissing, got %v", err)
	}
}

// Without helm the gate cannot render what it asserts on; that is an error,
// never an advisory pass (quality/helmrender's policy).
func TestCheck_HelmAbsent_IsErrHelmUnavailable(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, chartPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Setenv("PATH", "/nonexistent")
	if _, err := violationOf(Check(Config{RepoRoot: root})); !errors.Is(err, helmrender.ErrHelmUnavailable) {
		t.Fatalf("want helmrender.ErrHelmUnavailable, got %v", err)
	}
}

func TestCheck_RealRepoWithHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH — skipping LIVE render")
	}
	root := qtestutil.Root(t)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if err != nil {
		t.Fatalf("real-repo violation: %v; %v", err, outcome.Failures)
	}
}

// The tenant operator refuses to start without GITEA_TOKEN, and reads it from the
// api binary's path. Another key resolving under api/secrets/ does not stand in for it.
func TestTenantOperatorGiteaTokenResolvesFromTheAPIPath(t *testing.T) {
	cr := func(secretKey, key string) []byte {
		return []byte("kind: ExternalSecret\nmetadata:\n  name: loop-runtime-tenant-operator\nspec:\n  data:\n" +
			"    - secretKey: " + secretKey + "\n      remoteRef:\n        key: " + key + "\n        property: value\n---\n")
	}
	if !tenantOperatorGiteaTokenFromAPI(cr("GITEA_TOKEN", "loop-runtime/vault-local/api/secrets/gitea/token"), "vault-local") {
		t.Error("GITEA_TOKEN from api/secrets/gitea/token was not recognised")
	}
	if tenantOperatorGiteaTokenFromAPI(cr("OTHER_TOKEN", "loop-runtime/vault-local/api/secrets/gitea/token"), "vault-local") {
		t.Error("a key other than GITEA_TOKEN passed for it")
	}
	if tenantOperatorGiteaTokenFromAPI(cr("GITEA_TOKEN", "loop-runtime/vault-local/operators/secrets/gitea/token"), "vault-local") {
		t.Error("GITEA_TOKEN from the operators path passed for the api path")
	}
	twice := []byte(strings.Replace(string(cr("GITEA_TOKEN", "loop-runtime/vault-local/api/secrets/gitea/token")), "---\n",
		"    - secretKey: GITEA_TOKEN\n      remoteRef:\n        key: loop-runtime/vault-local/operators/secrets/digitalocean/token\n---\n", 1))
	if tenantOperatorGiteaTokenFromAPI(twice, "vault-local") {
		t.Error("a second GITEA_TOKEN mapping to another path passed")
	}
}
