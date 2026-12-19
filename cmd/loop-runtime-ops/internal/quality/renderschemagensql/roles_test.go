// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package renderschemagensql

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// repoRoot is the repository root, four levels above this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

// A migration that guards its role (000023 does) refuses any other one, so the
// render must apply the chain as exactly that role. The render migrated as
// `loop-runtime` after the rename to loop_runtime and failed on 000023.
func TestRenderMigratesAsTheRoleTheMigrationsRequire(t *testing.T) {
	dir := filepath.Join(repoRoot(t), migrationsSubdir)
	files, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list migrations in %s: %v (found %d)", dir, err, len(files))
	}
	guard := regexp.MustCompile(`current_user\s*<>\s*'([^']+)'`)
	required := map[string]string{}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, m := range guard.FindAllStringSubmatch(string(body), -1) {
			required[m[1]] = filepath.Base(f)
		}
	}
	if len(required) == 0 {
		t.Fatalf("no migration guards its role; this test has nothing to check against")
	}

	dsn, err := url.Parse(migrateDSN("54321"))
	if err != nil {
		t.Fatalf("parse migrate DSN: %v", err)
	}
	for role, migration := range required {
		if dsn.User.Username() != role {
			t.Errorf("the render migrates as %q; %s runs only as %q", dsn.User.Username(), migration, role)
		}
	}
}
