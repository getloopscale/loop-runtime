// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// External Secrets 0.17 stops serving external-secrets.io/v1beta1 (#347): a manifest, chart
// or client that still asks for it is refused once the operator moves past 0.16. History in
// docs and the changelog may name it; nothing that is applied or sent may.
func TestNothingAppliedAsksForTheExternalSecretsV1beta1API(t *testing.T) {
	root := repoRoot()
	var found []string
	for _, dir := range []string{"api", "charts", "infra", "operators", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "node_modules", ".terraform", "testdata", "dist":
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".yaml", ".yml", ".tpl", ".gotmpl", ".go", ".ts", ".sh", ".json":
			default:
				return nil
			}
			if strings.HasSuffix(path, "external_secrets_api_version_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			text := string(data)
			if strings.Contains(text, "external-secrets.io/v1beta1") ||
				(strings.Contains(text, `Group:    "external-secrets.io"`) && strings.Contains(text, `Version:  "v1beta1"`)) {
				rel, _ := filepath.Rel(root, path)
				found = append(found, rel)
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	for _, f := range found {
		t.Errorf("%s asks for external-secrets.io/v1beta1; use v1", f)
	}
}
