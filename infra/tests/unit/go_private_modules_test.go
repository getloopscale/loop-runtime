// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GOPRIVATE names only the organization's private modules. A public module listed there is
// fetched straight from its git host and checked against go.sum alone, so a tag moved on
// that host after go.sum was written fails every build that fetches it that way, while a
// build that goes through the module proxy still gets the content sum.golang.org recorded.
// argo-workflows-go v0.8.0 did exactly that on 2026-12-09: the GitHub tag now points at
// rewritten history, and CI on GitHub Actions failed with "checksum mismatch".
const privateGoModules = "github.com/getloopscale/contracts"

var goPrivateSetting = regexp.MustCompile(`GOPRIVATE[=:]\s*(\S+)`)

func TestGoPrivateListsOnlyThePrivateModules(t *testing.T) {
	root := repoRoot()
	var files []string
	for _, pattern := range []string{".github/workflows/*.yml", "api/Dockerfile", "operators/Dockerfile.*", "infra/images/*/Dockerfile"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	found := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range goPrivateSetting.FindAllStringSubmatch(string(raw), -1) {
			found++
			if got := strings.Trim(m[1], `"'`); got != privateGoModules {
				rel, _ := filepath.Rel(root, f)
				t.Errorf("%s sets GOPRIVATE=%s, want %s: a public module listed there skips the checksum database", rel, got, privateGoModules)
			}
		}
	}
	if found == 0 {
		t.Fatal("no GOPRIVATE setting found; the file patterns no longer match where builds set it")
	}
}
