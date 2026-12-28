// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// directRun is a script a helmfile script runs by its path, not through bash, so the file
// must be executable: lib/registry-writer-kubeconfig.sh was not, and every rebuild failed at
// post-core with "Permission denied".
var directRun = regexp.MustCompile(`(?m)(^|[^\w/.-])"\$SCRIPT_DIR/([\w./-]+\.sh)"`)
var throughBash = regexp.MustCompile(`(bash|sh|source|\.)\s+$`)

func TestEveryScriptAHelmfileScriptRunsByItsPathIsExecutable(t *testing.T) {
	dir := filepath.Join(repoRoot(), "infra", "helmfile", "scripts")
	callers, err := filepath.Glob(filepath.Join(dir, "*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, caller := range callers {
		raw, err := os.ReadFile(caller)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, m := range directRun.FindAllStringSubmatchIndex(text, -1) {
			if throughBash.MatchString(text[:m[4]-len(`"$SCRIPT_DIR/`)]) {
				continue
			}
			target := filepath.Join(dir, text[m[4]:m[5]])
			info, err := os.Stat(target)
			if err != nil {
				t.Errorf("%s runs %s, which does not exist", filepath.Base(caller), text[m[4]:m[5]])
				continue
			}
			checked++
			if info.Mode()&0o111 == 0 {
				t.Errorf("%s runs %s by its path, and it is not executable", filepath.Base(caller), text[m[4]:m[5]])
			}
		}
	}
	if checked == 0 {
		t.Fatal("no helmfile script runs another by its path, so the pattern no longer matches them")
	}
}
