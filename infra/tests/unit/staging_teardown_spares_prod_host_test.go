// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The production on the second staging host (infra/prod-host, #1910) lives beside staging's
// Docker objects. The staging teardown (`task staging:down`, which the 06:00 rebuild runs)
// must remove only what carries the emulator's labels, and never prune: an unlabelled
// container, network or volume on the same engine is not staging's.

// teardownCommands: a Docker engine that answers a label filter with the objects carrying
// that label only, as dockerd does, and otherwise lists everything, labelled or not. The
// emulator's container is emu-1 and its VPC network vpc-1; prod-1 and prod-net carry no
// emulator label.
var teardownCommands = map[string]string{
	"docker": `echo "docker $*" >>"$STUB/calls"
case "$*" in
  "ps -aq --filter label=aws-emulator.service") echo emu-1 ;;
  "network ls -q --filter label=aws-emulator.vpc-id") echo vpc-1 ;;
  "ps -aq"*|"network ls -q"*|"volume ls -q"*) printf 'emu-1\nprod-1\nvpc-1\nprod-net\n' ;;
  rm*|"network rm"*|"volume rm"*) ;;
  *prune*) ;;
  *) echo "unexpected docker $*" >&2; exit 99 ;;
esac`,
	"kind":      `echo "kind $*" >>"$STUB/calls"; [[ $1 == get ]] && printf 'eks-us-east-1-loop-runtime-staging-cell-1\n'; exit 0`,
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"`,
	"rm":        `echo "rm $*" >>"$STUB/calls"`,
}

// stagingDownScript is the down task's shell, without the commands that run another staging
// script (velero-drain.sh, sandbox.sh): those act on the clusters and on the staging host's
// rootless sandbox engine, and TestNoStagingScriptReachesProductionOrPrunesDocker covers them.
func stagingDownScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file taskfile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	down, ok := file.Tasks["down"]
	if !ok {
		t.Fatal("taskfiles/staging.yml has no task down")
	}
	var script []string
	for _, cmd := range down.Cmds {
		switch c := cmd.(type) {
		case string:
			if !strings.HasPrefix(strings.TrimSpace(c), "bash infra/staging/") {
				script = append(script, c)
			}
		case map[string]any:
			if s, ok := c["cmd"].(string); ok {
				script = append(script, s)
			}
		}
	}
	if len(script) == 0 {
		t.Fatal("the down task runs no command of its own")
	}
	return strings.Join(script, "\n")
}

func TestStagingTeardownRemovesOnlyTheEmulatorsLabelledObjects(t *testing.T) {
	s := newClusterStub(t, teardownCommands, map[string]string{})
	cmd := exec.Command("/bin/bash", "-c", stagingDownScript(t))
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(s.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+s.dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the down task's commands: %v\n%s", err, out)
	}
	calls := s.calls()
	for _, line := range strings.Split(calls, "\n") {
		switch {
		case strings.Contains(line, "prune"):
			t.Errorf("the teardown prunes, which removes objects of every owner: %s", line)
		case strings.HasPrefix(line, "docker rm") && line != "docker rm -f emu-1":
			t.Errorf("the teardown removed a container the emulator's label did not list: %s", line)
		case strings.HasPrefix(line, "docker network rm") && line != "docker network rm vpc-1":
			t.Errorf("the teardown removed a network the emulator's label did not list: %s", line)
		case strings.HasPrefix(line, "docker volume rm"):
			t.Errorf("the teardown removed a volume: %s", line)
		case strings.HasPrefix(line, "rm "):
			for _, target := range strings.Fields(line)[1:] {
				if !strings.HasPrefix(target, "-") && !strings.HasPrefix(target, "/var/lib/aws-emulator") {
					t.Errorf("the teardown deletes %s, outside the emulator's state", target)
				}
			}
		case strings.HasPrefix(line, "kind delete") && !strings.Contains(line, "--name eks-"):
			t.Errorf("the teardown deleted a kind cluster that is not the emulator's: %s", line)
		}
	}
	for _, want := range []string{"docker rm -f emu-1", "docker network rm vpc-1"} {
		if !strings.Contains(calls, want) {
			t.Errorf("the teardown did not run %q, so this test no longer sees what it removes:\n%s", want, calls)
		}
	}
	for _, line := range strings.Split(calls, "\n") {
		for _, prod := range []string{"prod-1", "prod-net", "loopscale-prod", "k3s", "rancher"} {
			if strings.Contains(line, prod) {
				t.Errorf("the teardown touched %s, which is not staging's: %s", prod, line)
			}
		}
	}
}

// No staging script names production's paths or unit, and none prunes Docker: the zone
// host's engine is the same engine production's machine reads.
func TestNoStagingScriptReachesProductionOrPrunesDocker(t *testing.T) {
	var scripts []string
	err := filepath.Walk(filepath.Join(repoRoot(), "infra", "staging"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && (strings.HasSuffix(path, ".sh") || strings.HasSuffix(path, ".service")) {
			scripts = append(scripts, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	scripts = append(scripts, filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if len(scripts) < 10 {
		t.Fatalf("found %d staging scripts, the walk is wrong", len(scripts))
	}
	for _, path := range scripts {
		content := readFile(t, path)
		rel, _ := filepath.Rel(repoRoot(), path)
		for _, forbidden := range []string{"/var/lib/loopscale-prod", "/etc/loopscale-prod", "loopscale-prod-k3s", "/etc/rancher", "/var/lib/rancher"} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s names %s, which belongs to the production on the zone host", rel, forbidden)
			}
		}
		for _, line := range strings.Split(content, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.Contains(trimmed, "docker") && strings.Contains(trimmed, " prune") {
				t.Errorf("%s prunes Docker: %s", rel, trimmed)
			}
		}
	}
}
