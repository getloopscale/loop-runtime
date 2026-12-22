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

// The kind tests of the operator apply package run on every tier and `CI gate` requires them:
// they use no secret, so neither a fork nor a path filter may skip them.

func TestCIGateRequiresTheOperatorApplyKindTests(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"pull request, green", map[string]string{"OPERATOR_APPLY_KIND": "success"}, false},
		{"pull request, red", map[string]string{"OPERATOR_APPLY_KIND": "failure"}, true},
		{"pull request, cancelled", map[string]string{"OPERATOR_APPLY_KIND": "cancelled"}, true},
		{"pull request, skipped", map[string]string{"OPERATOR_APPLY_KIND": "skipped"}, true},
		{"fork pull request, skipped", map[string]string{"IS_FORK": "true", "GO": "skipped", "TENANT": "skipped", "OPERATOR_APPLY_KIND": "skipped"}, true},
		{"push to develop, red", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "FORMAL": "success", "OPERATOR_APPLY_KIND": "failure"}, true},
		{"push to develop, green", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "FORMAL": "success", "OPERATOR_APPLY_KIND": "success"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PREPROD_PINS": "skipped"}
			for k, v := range c.env {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsTheOperatorApplyKindTestsOnEveryTier(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	job, ok := jobs["operator-apply-kind"]
	if !ok {
		t.Fatal("ci.yml has no operator-apply-kind job")
	}
	if job.Uses != "./.github/workflows/operator-apply-kind.yml" {
		t.Errorf("operator-apply-kind must call operator-apply-kind.yml, calls %q", job.Uses)
	}
	if job.If != "" {
		t.Errorf("operator-apply-kind runs on every tier, but has the condition %q", job.If)
	}
	found := false
	for _, n := range toStrings(jobs["ci-gate"].Needs) {
		found = found || n == "operator-apply-kind"
	}
	if !found {
		t.Errorf("CI gate does not need operator-apply-kind: %v", jobs["ci-gate"].Needs)
	}
	if want := "${{ needs.operator-apply-kind.result }}"; jobs["ci-gate"].Steps[0].Env["OPERATOR_APPLY_KIND"] != want {
		t.Errorf("CI gate reads OPERATOR_APPLY_KIND from %q, want %q", jobs["ci-gate"].Steps[0].Env["OPERATOR_APPLY_KIND"], want)
	}
}

// The kind job runs the tests built with the kind tag against a cluster install.sh made, and
// fails as a job when they fail.
func TestOperatorApplyKindJobRunsTheKindTests(t *testing.T) {
	job, ok := ciJobs(t, "operator-apply-kind.yml")["kind"]
	if !ok {
		t.Fatal("operator-apply-kind.yml has no kind job")
	}
	if job.ContinueOnError != nil {
		t.Errorf("the kind job sets continue-on-error: %v", job.ContinueOnError)
	}
	var install, tests bool
	for _, s := range job.Steps {
		install = install || strings.Contains(s.Run, "infra/tests/kind/operator-apply/install.sh")
		if strings.Contains(s.Run, "go test -tags kind") && strings.Contains(s.Run, "./internal/apply/...") {
			tests = true
			if s.Env["KIND_NODE"] == "" {
				t.Error("the kind tests run without KIND_NODE")
			}
		}
		if strings.Contains(s.Run, "|| true") {
			t.Errorf("step %q swallows a failure with || true", s.Name)
		}
	}
	if !install || !tests {
		t.Errorf("the kind job must install the cell (%v) and run the kind tests (%v)", install, tests)
	}
}

// check-images.sh decides whether the controllers of the kind cell run the images images.lock
// pins, from the imageIDs the node reports.
func TestKindCellRunsOnlyThePinnedControllerImages(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "images.lock")
	if err := os.WriteFile(lock, []byte("# repository\ttag\tdigest\n"+
		"quay.io/a/controller\tv1\tsha256:"+strings.Repeat("a", 64)+"\n"+
		"quay.io/b/webhook\tv1\tsha256:"+strings.Repeat("b", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idA := "quay.io/a/controller@sha256:" + strings.Repeat("a", 64)
	idB := "quay.io/b/webhook@sha256:" + strings.Repeat("b", 64)
	moved := "quay.io/a/controller@sha256:" + strings.Repeat("c", 64)
	cases := []struct {
		name    string
		stdin   string
		wantErr string
	}{
		{"every pinned image runs", idA + "\n" + idB + "\n" + idA + "\n", ""},
		{"a container runs a digest the lock does not pin", idA + "\n" + idB + "\n" + moved + "\n", "is not pinned"},
		{"a pinned image runs nowhere", idA + "\n", "runs in no container"},
		{"no container reports an image", "\n", "no controller container"},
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
