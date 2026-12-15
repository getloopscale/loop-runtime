// Hermetic tests for the vaultpromalerts gate.
// Migrated from bash test infra/tests/check-vault-prom-alerts_test.sh
// (M-Migrate2 2026-07-10 M16 T3.3 Wave 2).
package vaultpromalerts

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdirall: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writefile: %v", err)
	}
}

// canonicalRuleBody has the expected alert with its severity/runbook/team/domain labels.
const canonicalRuleBody = `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: vault-audit-alerts
spec:
  groups:
    - name: vault
      rules:
        - alert: VaultSealedOrDown
          expr: vault_sealed == 1
          labels:
            severity: critical
            team: platform-security
            domain: vault
          annotations:
            runbook_url: https://runbooks/vault-sealed
`

func TestCheck_HappyPath_PASS(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ruleFileRel), canonicalRuleBody)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if err != nil {
		t.Fatalf("expected nil, got %v; %v", err, outcome.Failures)
	}
	if len(outcome.Failures) != 0 {
		t.Fatalf("expected 0 failures, got %v", outcome.Failures)
	}
}

func TestCheck_MissingFile_FAIL(t *testing.T) {
	root := t.TempDir()
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations, got %v", err)
	}
	if !hasSubstring(outcome.Failures, "PrometheusRule file missing") {
		t.Fatalf("expected missing-file failure, got %v", outcome.Failures)
	}
}

func TestCheck_MissingAlert_FAIL(t *testing.T) {
	root := t.TempDir()
	// Remove VaultSealedOrDown from canonical body.
	broken := canonicalRuleBody
	broken = replaceFirst(broken, "- alert: VaultSealedOrDown", "- alert: DifferentAlert")
	writeFile(t, filepath.Join(root, ruleFileRel), broken)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations, got %v", err)
	}
	if !hasSubstring(outcome.Failures, "VaultSealedOrDown MISSING") {
		t.Fatalf("expected VaultSealedOrDown failure, got %v", outcome.Failures)
	}
}

func TestCheck_NonCriticalSeverity_FAIL(t *testing.T) {
	root := t.TempDir()
	broken := replaceFirst(canonicalRuleBody, "severity: critical\n            team: platform-security\n            domain: vault\n          annotations:\n            runbook_url: https://runbooks/vault-sealed",
		"severity: warning\n            team: platform-security\n            domain: vault\n          annotations:\n            runbook_url: https://runbooks/vault-sealed")
	writeFile(t, filepath.Join(root, ruleFileRel), broken)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations, got %v", err)
	}
	if !hasSubstring(outcome.Failures, "non-critical severities") {
		t.Fatalf("expected non-critical failure, got %v", outcome.Failures)
	}
}

func TestCheck_AlertWithoutRunbook_FAIL(t *testing.T) {
	root := t.TempDir()
	// A second alert that carries every label and no runbook.
	broken := canonicalRuleBody + `        - alert: VaultSomethingElse
          labels:
            severity: critical
            team: platform-security
            domain: vault
`
	writeFile(t, filepath.Join(root, ruleFileRel), broken)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations, got %v", err)
	}
	if !hasSubstring(outcome.Failures, "runbook_url") {
		t.Fatalf("expected a runbook_url failure, got %v", outcome.Failures)
	}
}

func TestCheck_RealRepoPasses(t *testing.T) {
	root := qtestutil.Root(t)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if err != nil {
		t.Fatalf("real repo violation: %v; %v", err, outcome.Failures)
	}
}

// replaceFirst replaces the first occurrence of old with new in s.
func replaceFirst(s, old, new string) string {
	i := indexOf(s, old)
	if i < 0 {
		return s
	}
	return s[:i] + new + s[i+len(old):]
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func hasSubstring(failures []string, substr string) bool {
	for _, f := range failures {
		if indexOf(f, substr) >= 0 {
			return true
		}
	}
	return false
}
