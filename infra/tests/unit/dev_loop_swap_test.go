// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Deployments a kubectl stub serves for the API: two run the API image, beside a sidecar of
// another image the round must leave alone.
const devLoopSwapDeployments = `{"items":[
 {"metadata":{"name":"loop-runtime-api"},"spec":{"template":{"spec":{"containers":[
  {"name":"api","image":"ghcr.io/getloopscale/loopruntime-api:develop-abc1234"},
  {"name":"proxy","image":"ghcr.io/getloopscale/oauth-proxy:v1"}]}}}},
 {"metadata":{"name":"loop-runtime-mcp"},"spec":{"template":{"spec":{"containers":[
  {"name":"mcp","image":"ghcr.io/getloopscale/loopruntime-api:develop-abc1234"}]}}}}]}`

// The cell operator's Deployment on cell-1, which the round swaps with the API.
const devLoopSwapCellDeployments = `{"items":[
 {"metadata":{"name":"loop-runtime-release-operator"},"spec":{"template":{"spec":{"containers":[
  {"name":"operator","image":"ghcr.io/getloopscale/loopruntime-cell-operator:develop-abc1234"}]}}}}]}`

// A round swaps the image of every container that runs the component's image, with no helm
// release written, and puts each one back on the image it had, even when the round fails
// after the swap.
func TestADevRoundSwapsImagesInPlaceAndPutsEachBack(t *testing.T) {
	stubs, logFile, left, state := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir(), t.TempDir()
	repo := newDevLoopRepo(t)
	if err := os.WriteFile(filepath.Join(state, "handled"), []byte(repo.base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("curl", "#!/bin/sh\necho '{\"token\":\"t\"}'\n")
	write("helm", "#!/bin/sh\necho \"helm $*\" >>"+logFile+"\nexit 1\n")
	write("core.json", devLoopSwapDeployments)
	write("cell.json", devLoopSwapCellDeployments)
	write("kubectl", "#!/bin/sh\necho \"kubectl $*\" >>"+logFile+"\n"+
		"case \"$*\" in *'cell-1'*'get deploy -o json'*) cat "+filepath.Join(stubs, "cell.json")+";;\n"+
		"*'get deploy -o json'*) cat "+filepath.Join(stubs, "core.json")+";; esac\n")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), repo.sha, "j10", "api")
	cmd.Env = append(os.Environ(),
		"PATH="+stubs+":"+os.Getenv("PATH"),
		"DEV_LOOP_LOCK_DIR="+t.TempDir(),
		"DEV_LOOP_LEFT_DIR="+left,
		"DEV_LOOP_KENV=/nonexistent",
		// The commit has no infra/validate/validate.sh, so its journey fails after the swap.
		"DEV_LOOP_STUB_PORT=18998",
		"DEV_LOOP_REBUILD_WINDOW_UTC="+time.Now().UTC().Add(12*time.Hour).Format("15:04"),
	)
	cmd.Env = append(cmd.Env, repo.env(state)...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("a round whose journey cannot run succeeded:\n%s", out)
	}
	calls, _ := os.ReadFile(logFile)
	log := string(calls)
	dev := "ghcr.io/getloopscale/loopruntime-api:dev-" + repo.sha[:7]
	want := []string{
		"set image deploy/loop-runtime-api api=" + dev,
		"set image deploy/loop-runtime-mcp mcp=" + dev,
		"set image deploy/loop-runtime-release-operator operator=ghcr.io/getloopscale/loopruntime-cell-operator:dev-" + repo.sha[:7],
		"set image deploy/loop-runtime-api api=ghcr.io/getloopscale/loopruntime-api:develop-abc1234",
		"set image deploy/loop-runtime-mcp mcp=ghcr.io/getloopscale/loopruntime-api:develop-abc1234",
	}
	last := -1
	for _, w := range want {
		i := strings.Index(log, w)
		if i <= last {
			t.Errorf("kubectl calls lack %q after the previous step:\n%s\nround output:\n%s", w, log, out)
		}
		last = i
	}
	if strings.Contains(log, "proxy=") || strings.Contains(log, "helm ") {
		t.Errorf("the round touched the sidecar or called helm:\n%s", log)
	}
	if !strings.Contains(log, "set image deploy/loop-runtime-release-operator operator=ghcr.io/getloopscale/loopruntime-cell-operator:develop-abc1234") {
		t.Errorf("the cell operator was not put back:\n%s", log)
	}
	if entries, _ := os.ReadDir(left); len(entries) != 0 {
		t.Errorf("%d dev image markers left after every image went back", len(entries))
	}
}
