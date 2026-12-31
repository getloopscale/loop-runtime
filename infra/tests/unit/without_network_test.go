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

// The chart shards of ci.yml run under .github/scripts/without_network.sh (#2006): a chart test
// that downloads a chart, an index or a module fails on the pull request that adds the download.

func runWithoutNetwork(t *testing.T, path string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), ".github", "scripts", "without_network.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+path)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestWithoutNetworkGivesTheCommandADeadProxyAndNoModuleDownloads(t *testing.T) {
	out, err := runWithoutNetwork(t, os.Getenv("PATH"), "env")
	if err != nil {
		t.Fatalf("without_network.sh env: %v\n%s", err, out)
	}
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:1", "https_proxy=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1", "NO_PROXY=\n", "GOPROXY=off", "-mod=readonly", "HELM_CACHE_HOME=", "HELM_CONFIG_HOME="} {
		if !strings.Contains(out, want) {
			t.Errorf("the command's environment lacks %q:\n%s", want, out)
		}
	}
}

func TestWithoutNetworkStopsACommandThatReachesForTheNetwork(t *testing.T) {
	out, err := runWithoutNetwork(t, os.Getenv("PATH"), "curl", "-fsS", "--max-time", "20", "-o", "/dev/null", "https://kubernetes-sigs.github.io/metrics-server/index.yaml")
	if err == nil {
		t.Fatalf("a download went through the blocked network:\n%s", out)
	}
}

// A block that does not hold proves nothing: the run fails before the command.
func TestWithoutNetworkFailsWhenTheBlockDoesNotHold(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "curl", "exit 0\n")
	marker := filepath.Join(t.TempDir(), "ran")
	out, err := runWithoutNetwork(t, bin+string(os.PathListSeparator)+os.Getenv("PATH"), "touch", marker)
	if err == nil || !strings.Contains(out, "still answers") {
		t.Fatalf("a probe that answers must fail the run and say so, got err %v:\n%s", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran though the block did not hold")
	}
}

// The chart shards fetch, before the block, the modules of every module a chart test runs go in:
// the operators install contract lists the operators module's packages (go list -deps), and a
// merge group, which reads only main's module cache, failed it under the block with exit status
// 1 (baf10b3fb). ci.yml's chart shard and the heavy gate's both do it before without_network.sh.
func TestTheChartShardsFetchTheOperatorsModulesBeforeTheBlock(t *testing.T) {
	const fetch = "go -C ../../operators mod download"
	var step ciStep
	for _, s := range ciJobs(t, "ci.yml")["go"].Steps {
		if s.Name == "Test this shard of infra/tests/charts" {
			step = s
		}
	}
	gate, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-job.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, script, block string }{
		{"ci.yml's chart shard", step.Run, "bash ../../.github/scripts/without_network.sh go test"},
		{"the heavy gate's chart part", string(gate), "blocked=(bash ../../.github/scripts/without_network.sh)"},
	} {
		f, b := strings.Index(c.script, fetch), strings.Index(c.script, c.block)
		if f < 0 || b < 0 || f > b {
			t.Errorf("%s does not run %q before %q (at %d, block at %d)", c.name, fetch, c.block, f, b)
		}
	}
}
