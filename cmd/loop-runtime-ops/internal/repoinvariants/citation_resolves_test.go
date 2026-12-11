// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package repoinvariants

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// A CODEOWNERS pattern anchored with a leading `/` is a repo-root path, by
// GitHub's own grammar. A pattern naming a deleted file assigns no reviewer and
// GitHub reports nothing, so every such pattern must resolve on disk.

// codeownersPathPattern matches a root-anchored CODEOWNERS pattern: the leading
// `/` is what makes it a path rather than a glob over basenames.
var codeownersPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9_./@-]+)`)

func TestCodeownersPatternsResolveOnDisk(t *testing.T) {
	root := qtestutil.MustRepoRoot()
	body, err := os.ReadFile(filepath.Join(root, ".github", "CODEOWNERS"))
	if err != nil {
		t.Fatalf("read CODEOWNERS: %v", err)
	}

	checked := 0
	for i, line := range strings.Split(string(body), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		m := codeownersPathPattern.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		checked++
		rel := strings.Trim(m[1], "/")
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Errorf(".github/CODEOWNERS:%d assigns ownership of %q, which does not exist — "+
				"the rule matches nothing and GitHub requests no review for it", i+1, m[1])
		}
	}

	// A scan that examined nothing has abstained, not passed.
	if checked == 0 {
		t.Fatal("found ZERO root-anchored patterns in CODEOWNERS: the parser is wrong, " +
			"so this test cannot vouch for anything")
	}
}
