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

// check-images.sh decides whether the controllers of the kind cell run the images images.lock
// pins, from the "<pod>/<container><TAB><imageID>" lines of every container they declare.
func TestKindCellRunsOnlyThePinnedControllerImages(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "images.lock")
	if err := os.WriteFile(lock, []byte("# repository\ttag\tdigest\n"+
		"quay.io/a/controller\tv1\tsha256:"+strings.Repeat("a", 64)+"\n"+
		"quay.io/b/webhook\tv1\tsha256:"+strings.Repeat("b", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idA := "controller-0/manager\tquay.io/a/controller@sha256:" + strings.Repeat("a", 64)
	idB := "webhook-0/server\tquay.io/b/webhook@sha256:" + strings.Repeat("b", 64)
	moved := "controller-1/manager\tquay.io/a/controller@sha256:" + strings.Repeat("c", 64)
	cases := []struct {
		name    string
		stdin   string
		wantErr string
	}{
		{"every pinned image runs", idA + "\n" + idB + "\n" + idA + "\n", ""},
		{"a container runs a digest the lock does not pin", idA + "\n" + idB + "\n" + moved + "\n", "is not pinned"},
		{"a pinned image runs nowhere", idA + "\n", "runs in no container"},
		{"no container is listed", "", "no controller container is listed"},
		{"a container reports no imageID", idA + "\n" + idB + "\nwebhook-0/init\t\n", "reports no imageID"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/tests/kind/operator-apply/check-images.sh"), lock)
			cmd.Stdin = strings.NewReader(c.stdin)
			out, err := cmd.CombinedOutput()
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("refused pinned images: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), c.wantErr) {
				t.Fatalf("err = %v, output %q, want a failure saying %q", err, out, c.wantErr)
			}
		})
	}
}

// kubectl supports one minor of skew with the API server. The kind job installs, through the
// lock installer, a kubectl of the node's minor from the cell's own lock, and not the
// lock's kubectl.
func TestOperatorApplyKindJobPinsAKubectlOfTheNodeMinor(t *testing.T) {
	root := repoRoot()
	cfg, err := os.ReadFile(filepath.Join(root, "infra/tests/kind/operator-apply/kind.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	node := ""
	for _, line := range strings.Split(string(cfg), "\n") {
		if _, after, ok := strings.Cut(line, "kindest/node:"); ok {
			node, _, _ = strings.Cut(after, "@")
		}
	}
	if node == "" {
		t.Fatal("kind.yaml names no kindest/node image")
	}
	minor := func(v string) string {
		parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
		if len(parts) < 2 {
			return v
		}
		return parts[0] + "." + parts[1]
	}
	lock, err := os.ReadFile(filepath.Join(root, "infra/tests/kind/operator-apply/kubectl.lock"))
	if err != nil {
		t.Fatal(err)
	}
	pins := 0
	for _, line := range strings.Split(string(lock), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 6 || fields[0] != "kubectl" {
			continue
		}
		pins++
		if minor(fields[1]) != minor(node) || len(fields[3]) != 64 {
			t.Errorf("kubectl.lock pins %s (sha256 %q) for a %s node", fields[1], fields[3], node)
		}
	}
	if pins == 0 {
		t.Error("kubectl.lock pins no kubectl")
	}
	installs := false
	for _, s := range ciJobs(t, "operator-apply-kind.yml")["kind"].Steps {
		if strings.Contains(s.Run, "^(kubectl") || strings.Contains(s.Run, "kubectl|") {
			t.Errorf("step %q installs the kubectl of infra/tools/tools.lock", s.Name)
		}
		if strings.Contains(s.Run, "infra/tests/kind/operator-apply/kubectl.lock") && strings.Contains(s.Run, "install-tools.sh") {
			installs = true
		}
	}
	if !installs {
		t.Error("the kind job does not install kubectl.lock with the lock installer")
	}
}
