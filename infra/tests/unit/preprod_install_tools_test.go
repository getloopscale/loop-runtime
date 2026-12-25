// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The preprod install checks every tool it uses before it touches a cluster. On 2026-12-16 the
// runner had no yq, and the install found out at its last step, twenty minutes in (#645).
func TestPreprodInstallNamesEveryMissingToolBeforeItStarts(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	// Every tool but yq and helmfile; aws records that it was called.
	for _, tool := range []string{"kubectl", "helm", "cosign", "go", "jq", "openssl", "python3"} {
		writeStub(t, bin, tool, "exit 0\n")
	}
	writeStub(t, bin, "aws", "echo aws \"$@\" >> \""+calls+"\"\n")
	for _, tool := range []string{"bash", "dirname", "mktemp", "rm", "printf", "cat", "sed", "grep", "tr", "env"} {
		if p, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}

	cmd := exec.Command(filepath.Join(repoRoot(), "infra", "preprod", "install.sh"), "platform")
	cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the install must stop when yq and helmfile are missing, it passed:\n%s", out)
	}
	for _, tool := range []string{"yq", "helmfile"} {
		if !strings.Contains(string(out), tool) {
			t.Errorf("the failure must name %s, got:\n%s", tool, out)
		}
	}
	if b, _ := os.ReadFile(calls); len(b) > 0 {
		t.Errorf("the install must stop before it calls aws, it called:\n%s", b)
	}
}

func writeStub(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}
