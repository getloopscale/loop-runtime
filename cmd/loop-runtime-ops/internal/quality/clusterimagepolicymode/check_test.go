// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package clusterimagepolicymode

import (
	"os"
	"path/filepath"
	"testing"
)

func setup(t *testing.T, valuesBody string, extraFiles map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if valuesBody != "<absent>" {
		p := filepath.Join(root, DefaultValuesFile)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, []byte(valuesBody), 0o644); err != nil {
			t.Fatalf("write values: %v", err)
		}
	}
	for rel, body := range extraFiles {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	return root
}

const warnValues = "clusterImagePolicy:\n  mode: warn\n  registries:\n    - foo\n"
const enforceValues = "clusterImagePolicy:\n  mode: enforce\n  registries:\n    - foo\n"

func TestModeWarnPasses(t *testing.T) {
	root := setup(t, warnValues, nil)
	o := Check(Config{Root: root})
	if !o.Pass || o.Mode != "warn" {
		t.Errorf("warn should pass, got %+v", o)
	}
}

func TestModeEnforcePasses(t *testing.T) {
	root := setup(t, enforceValues, nil)
	o := Check(Config{Root: root})
	if !o.Pass || o.Mode != "enforce" {
		t.Errorf("enforce should pass, got %+v", o)
	}
}

func TestQuotedModeStripped(t *testing.T) {
	root := setup(t, "clusterImagePolicy:\n  mode: \"warn\"\n", nil)
	o := Check(Config{Root: root})
	if !o.Pass || o.Mode != "warn" {
		t.Errorf("quoted warn should strip + pass, got %+v", o)
	}
}

func TestModeOutsideBlockIgnored(t *testing.T) {
	// A `mode:` under a DIFFERENT top-level key must not be read.
	root := setup(t, "clusterImagePolicy:\n  registries:\n    - foo\nother:\n  mode: enforce\n", nil)
	o := Check(Config{Root: root})
	if !o.Pass || o.Mode != "" {
		t.Errorf("mode outside the clusterImagePolicy block must be ignored, got %+v", o)
	}
}

func TestModeFieldAbsentPasses(t *testing.T) {
	root := setup(t, "clusterImagePolicy:\n  registries:\n    - foo\n", nil)
	o := Check(Config{Root: root})
	if !o.Pass || o.Mode != "" {
		t.Errorf("absent mode should pass, got %+v", o)
	}
}

// The values file is the gate's subject; when it cannot be read the mode was
// never checked, and that is not a pass.
func TestMissingValuesFileFails(t *testing.T) {
	root := setup(t, "<absent>", nil)
	if Check(Config{Root: root}).Pass {
		t.Error("an unreadable values.yaml must not pass")
	}
}

func TestUnknownModeFails(t *testing.T) {
	root := setup(t, "clusterImagePolicy:\n  mode: audit\n", nil)
	o := Check(Config{Root: root})
	if o.Pass || o.Mode != "audit" {
		t.Errorf("unknown mode must fail, got %+v", o)
	}
}
