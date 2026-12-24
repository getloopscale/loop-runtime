// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// ECR Public answers anonymous pulls from the shared addresses of GitHub's runners with
// "Data limit exceeded", and the emulator e2e failed on it before it installed anything
// (#1488). The emulator's harness pulls the two ECR Public images it needs from
// AWS_CLI_PULL and LBC_PULL when they are set; the workflow sets them to copies on our
// GHCR, which the emulator's mirror-image.sh makes once. These tests run that step with a
// stub crane and a stub mirror-image.sh.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const emulatorE2EMirrorStepID = "image-mirror"

func TestAWSEmulatorE2EPullsTheECRPublicImagesFromOurGHCRCopies(t *testing.T) {
	_, wf := readEmulatorE2EWorkflow(t)
	var mirror *emulatorE2EStep
	clusterStep := -1
	for _, job := range wf.Jobs {
		for i := range job.Steps {
			if job.Steps[i].ID == emulatorE2EMirrorStepID {
				mirror = &job.Steps[i]
			}
			if strings.Contains(job.Steps[i].Run, "fork/kubernetes/run.sh") {
				if mirror == nil {
					t.Fatalf("step %q runs the emulator's run.sh before any step with id %q sets AWS_CLI_PULL and LBC_PULL", job.Steps[i].Name, emulatorE2EMirrorStepID)
				}
				clusterStep = i
			}
		}
	}
	if mirror == nil || clusterStep < 0 {
		t.Fatalf("no step with id %q before the step that runs fork/kubernetes/run.sh", emulatorE2EMirrorStepID)
	}

	runnerTemp := t.TempDir()
	ci := filepath.Join(runnerTemp, "emulator", "source", "fork", "ci")
	if err := os.MkdirAll(ci, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ci, "images.env"),
		"AWS_CLI_PIN=public.ecr.aws/aws-cli/aws-cli:2.37.8@sha256:"+strings.Repeat("a", 64)+"\n"+
			"LBC_PIN=public.ecr.aws/eks/aws-load-balancer-controller:v3.6.3@sha256:"+strings.Repeat("b", 64)+"\n")
	calls := filepath.Join(runnerTemp, "calls")
	// The stub prints what the real script prints: the copy, pinned by the source's digest.
	writeExecutable(t, filepath.Join(ci, "mirror-image.sh"),
		"#!/usr/bin/env bash\necho \"mirror $1 $2\" >>"+calls+"\nsrc=${1%@*}\necho \"$2:${src##*:}@${1##*@}\"\n")
	bin := filepath.Join(runnerTemp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"crane", "go"} {
		writeExecutable(t, filepath.Join(bin, tool), "#!/usr/bin/env bash\necho \""+tool+" $*\" >>"+calls+"\n")
	}

	githubEnv := filepath.Join(runnerTemp, "github_env")
	cmd := exec.Command("bash", "-e", "-c", mirror.Run)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "RUNNER_TEMP="+runnerTemp, "GITHUB_ENV="+githubEnv)
	for k, v := range mirror.Env {
		v = strings.ReplaceAll(v, "${{ github.token }}", "token")
		v = strings.ReplaceAll(v, "${{ github.actor }}", "actor")
		v = strings.ReplaceAll(v, "${{ github.repository_owner }}", "getloopscale")
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the mirror step failed: %v\n%s", err, out)
	}

	exported := readEnvFile(t, githubEnv)
	for name, want := range map[string]string{
		"AWS_CLI_PULL": "ghcr.io/getloopscale/aws-cli:2.37.8@sha256:" + strings.Repeat("a", 64),
		"LBC_PULL":     "ghcr.io/getloopscale/aws-load-balancer-controller:v3.6.3@sha256:" + strings.Repeat("b", 64),
	} {
		if exported[name] != want {
			t.Errorf("%s = %q, want %q", name, exported[name], want)
		}
	}
	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recorded), "crane auth login ghcr.io") {
		t.Errorf("the step does not log crane in to ghcr.io, so the copy and the pulls go anonymous:\n%s", recorded)
	}
}

// The copy is made by the job's own token, which needs to write packages; nothing else
// gains a permission.
func TestAWSEmulatorE2EJobMayWritePackagesAndNothingMore(t *testing.T) {
	raw, _ := readEmulatorE2EWorkflow(t)
	var wf struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
		t.Errorf("workflow permissions = %v, want only contents: read", wf.Permissions)
	}
	for name, job := range wf.Jobs {
		want := map[string]string{"contents": "read", "packages": "write"}
		if len(job.Permissions) != len(want) {
			t.Errorf("job %s permissions = %v, want %v", name, job.Permissions, want)
			continue
		}
		for k, v := range want {
			if job.Permissions[k] != v {
				t.Errorf("job %s permissions = %v, want %v", name, job.Permissions, want)
			}
		}
	}
}

func readEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}
