// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pulumirequiredsecrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// buildFixture creates the minimum repo layout to satisfy the invariant:
// every required prod and drill key is a config entry.
func buildFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeFile(t, root, prodStackPath,
		"config:\n"+
			"  loop-runtime-infra:spacesAccessKeyId:\n    secure: v1:a\n"+
			"  loop-runtime-infra:spacesSecretAccessKey:\n    secure: v1:b\n"+
			"  loop-runtime-infra:digitaloceanToken:\n    secure: v1:c\n"+
			"  loop-runtime-infra:cfApiToken:\n    secure: v1:d\n",
	)
	writeFile(t, root, drillStackPath,
		"config:\n"+
			"  cfAccountId: some-account\n"+
			"  spacesAccessId: some-id\n"+
			"  spacesSecretKey: some-key\n",
	)
	return root
}

func TestCheck_CanonicalPasses(t *testing.T) {
	root := buildFixture(t)
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if err != nil {
		t.Fatalf("expected PASS, got err=%v failures=%v", err, outcome.Failures)
	}
}

func TestCheck_ProdMissingKeyFails(t *testing.T) {
	root := buildFixture(t)
	// Rewrite prod stack without cfApiToken.
	writeFile(t, root, prodStackPath,
		"config:\n"+
			"  loop-runtime-infra:spacesAccessKeyId:\n    secure: v1:a\n"+
			"  loop-runtime-infra:spacesSecretAccessKey:\n    secure: v1:b\n"+
			"  loop-runtime-infra:digitaloceanToken:\n    secure: v1:c\n",
	)
	_, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations when prod stack drops a key, got %v", err)
	}
}

// A key named only in a comment configures nothing.
func TestCheck_KeyOnlyInCommentFails(t *testing.T) {
	root := buildFixture(t)
	writeFile(t, root, prodStackPath,
		"config:\n"+
			"  # pulumi config set --secret cfApiToken <value> --stack prod\n"+
			"  loop-runtime-infra:spacesAccessKeyId:\n    secure: v1:a\n"+
			"  loop-runtime-infra:spacesSecretAccessKey:\n    secure: v1:b\n"+
			"  loop-runtime-infra:digitaloceanToken:\n    secure: v1:c\n",
	)
	_, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations when a key is only in a comment, got %v", err)
	}
}

func TestCheck_ProdStackMissingFails(t *testing.T) {
	root := t.TempDir()
	// No prod stack file.
	_, err := violationOf(Check(Config{RepoRoot: root}))
	if !errors.Is(err, ErrViolations) {
		t.Fatalf("expected ErrViolations when prod stack missing, got %v", err)
	}
}

func TestCheck_DrillStackTolerantWhenAbsent(t *testing.T) {
	root := buildFixture(t)
	// Delete drill stack — this MUST NOT fail (bash tolerates absence via `-f` guard).
	if err := os.Remove(filepath.Join(root, drillStackPath)); err != nil {
		t.Fatalf("remove drill: %v", err)
	}
	outcome, err := violationOf(Check(Config{RepoRoot: root}))
	if err != nil {
		t.Fatalf("expected PASS when drill stack absent (tolerant), got err=%v failures=%v", err, outcome.Failures)
	}
}

func TestCheck_RealRepoPasses(t *testing.T) {
	abs := qtestutil.RootFile(t, prodStackPath)
	outcome, checkErr := violationOf(Check(Config{RepoRoot: abs}))
	if checkErr != nil {
		t.Fatalf("real repo must satisfy invariant. err=%v failures=%v", checkErr, outcome.Failures)
	}
}
