// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A source the API publishes reaches a build only through `source-unpack`, which runner
// images before it do not carry. The build release refuses such a runner in a hook, but
// the core sync, which upgrades the API, runs before the build sync: an incompatible
// runner would be found only after the API had moved. clone-runner-check.sh runs the
// same check, from the chart's own hook manifest, before the core sync of staging and
// preprod. These tests run it with the real helm and yq and a stand-in kubectl.

const runnerCheckKubectl = `#!/bin/sh
echo "$*" >>"$FAKE_DIR/calls"
case "$*" in
  *"get namespace argo"*)
    case "$FAKE_NAMESPACE" in
      present) echo namespace/argo; exit 0 ;;
      absent) echo 'Error from server (NotFound): namespaces "argo" not found' >&2; exit 1 ;;
      other-notfound) echo 'Error from server (NotFound): the server could not find the requested resource' >&2; exit 1 ;;
      *) echo 'Unable to connect to the server: dial tcp: i/o timeout' >&2; exit 1 ;;
    esac ;;
  *"apply -f -"*|*"create -f -"*)
    cat >"$FAKE_DIR/applied"
    yq -r '.metadata.name' "$FAKE_DIR/applied" >>"$FAKE_DIR/names"
    echo "${FAKE_UID:-uid-1}"; exit 0 ;;
  *"get job loop-runtime-clone-runner-check"*)
    image=$(yq -r '.spec.template.spec.containers[0].image' "$FAKE_DIR/applied")
    echo "${FAKE_SEEN_UID:-uid-1} ${FAKE_SEEN_IMAGE:-$image} $FAKE_JOB"; exit 0 ;;
  # kubectl reads the DeleteOptions from stdin. A stand-in that exits without reading them
  # breaks the pipe the check writes them into, and under load its pipefail failed the delete.
  *"delete --raw "*)
    cat >"$FAKE_DIR/deleted"; exit 0 ;;
esac
exit 0
`

type runnerCheck struct {
	out     string
	err     error
	calls   string
	applied string
	names   string
	deleted string
}

func runRunnerCheck(t *testing.T, stateValues string, env ...string) runnerCheck {
	t.Helper()
	for _, tool := range []string{"helm", "yq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required: %v", tool, err)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"kubectl": runnerCheckKubectl, "sleep": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	args := []string{filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "clone-runner-check.sh"),
		"build", filepath.Join(repoRoot(), "infra", "helmfile", "environments", "staging.yaml")}
	if stateValues != "" {
		path := filepath.Join(dir, "state-values.json")
		if err := os.WriteFile(path, []byte(stateValues), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	run := exec.Command("bash", args...)
	run.Dir = repoRoot()
	run.Env = append(os.Environ(), append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "FAKE_DIR=" + dir}, env...)...)
	out, err := run.CombinedOutput()
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // inside the test's directory
		return string(b)
	}
	return runnerCheck{out: string(out), err: err, calls: read("calls"), applied: read("applied"), names: read("names"), deleted: read("deleted")}
}

func TestTheRunnerIsCheckedBeforeThePlatformMoves(t *testing.T) {
	pinned := `{"platformImages":{"tags":{"loopruntime-clone-runner":"develop-abc1234"}}}`

	t.Run("runs the chart's check on the runner the deploy pins", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Complete")
		if r.err != nil {
			t.Fatalf("the check failed on a runner that passed: %v\n%s", r.err, r.out)
		}
		var job struct {
			Kind     string
			Metadata struct{ Name, Namespace string }
			Spec     struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Image   string
							Command []string
						}
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(r.applied), &job); err != nil {
			t.Fatalf("applied manifest: %v\n%s", err, r.applied)
		}
		c := job.Spec.Template.Spec.Containers
		if job.Kind != "Job" || job.Metadata.Namespace != "argo" || len(c) != 1 ||
			c[0].Image != "ghcr.io/getloopscale/loopruntime-clone-runner:develop-abc1234" ||
			strings.Join(c[0].Command, " ") != "source-unpack --self-check" {
			t.Fatalf("applied %+v; want the hook's Job in argo running source-unpack --self-check on the pinned runner", job)
		}
		if !strings.Contains(r.calls, "--context build") {
			t.Fatalf("the check did not run on the build cluster:\n%s", r.calls)
		}
	})
	t.Run("creates its Job and deletes it by the UID it created", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Complete")
		if r.err != nil {
			t.Fatalf("check: %v\n%s", r.err, r.out)
		}
		if !strings.Contains(r.calls, "create -f -") || strings.Contains(r.calls, "apply -f -") {
			t.Fatalf("the Job must be created, so a Job of the same name is never taken over:\n%s", r.calls)
		}
		if strings.Contains(r.calls, " delete job ") {
			t.Fatalf("the check deleted a Job by name, which another run may hold by then:\n%s", r.calls)
		}
		if !strings.Contains(r.calls, "delete --raw /apis/batch/v1/namespaces/argo/jobs/"+strings.TrimSpace(r.names)) {
			t.Fatalf("the check did not delete its Job through the API with a UID precondition:\n%s", r.calls)
		}
		if !strings.Contains(r.deleted, `"preconditions":{"uid":"uid-1"}`) {
			t.Fatalf("the delete does not hold the UID of the Job the check created: %q", r.deleted)
		}
	})
	// A body larger than a pipe's buffer (64 KiB on Linux) is still being written when a reader
	// that does not read it exits, so the write always breaks the pipe: what a loaded host did
	// now and then to the short body (#1941).
	t.Run("deletes its Job whatever the size of the delete body", func(t *testing.T) {
		uid := strings.Repeat("u", 70*1024)
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Complete", "FAKE_UID="+uid, "FAKE_SEEN_UID="+uid)
		if r.err != nil {
			t.Fatalf("check: %v\n%s", r.err, r.out)
		}
	})
	t.Run("fails when the Job it reads is not the one it created", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Complete", "FAKE_SEEN_UID=uid-2")
		if r.err == nil {
			t.Fatalf("the check passed on the result of another Job:\n%s", r.out)
		}
	})
	t.Run("fails when the Job runs another image", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Complete", "FAKE_SEEN_IMAGE=ghcr.io/getloopscale/loopruntime-clone-runner:old")
		if r.err == nil {
			t.Fatalf("the check passed on a Job that ran another image:\n%s", r.out)
		}
	})
	t.Run("falls back to the environment's pin", func(t *testing.T) {
		r := runRunnerCheck(t, "", "FAKE_NAMESPACE=present", "FAKE_JOB=Complete")
		if r.err != nil {
			t.Fatalf("check: %v\n%s", r.err, r.out)
		}
		if !strings.Contains(r.applied, "image: ghcr.io/getloopscale/loopruntime-clone-runner:develop-") {
			t.Fatalf("applied no runner of the environment's pin:\n%s", r.applied)
		}
	})
	t.Run("fails when the runner cannot unpack a source", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=Failed")
		if r.err == nil {
			t.Fatalf("the check passed on a runner whose job failed:\n%s", r.out)
		}
	})
	t.Run("fails when the job never finishes", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=present", "FAKE_JOB=", "CLONE_RUNNER_CHECK_ATTEMPTS=3")
		if r.err == nil {
			t.Fatalf("the check passed on a job that never finished:\n%s", r.out)
		}
	})
	t.Run("fails when the cluster does not answer", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=unreachable", "FAKE_JOB=Complete")
		if r.err == nil || r.applied != "" {
			t.Fatalf("the check passed or applied while the cluster did not answer (err=%v):\n%s", r.err, r.out)
		}
	})
	t.Run("fails on any other NotFound than the argo namespace", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=other-notfound", "FAKE_JOB=Complete")
		if r.err == nil || r.applied != "" {
			t.Fatalf("a NotFound that is not the argo namespace was taken for a first install (err=%v):\n%s", r.err, r.out)
		}
	})
	t.Run("leaves a first install to the release hook", func(t *testing.T) {
		r := runRunnerCheck(t, pinned, "FAKE_NAMESPACE=absent", "FAKE_JOB=Failed")
		if r.err != nil || r.applied != "" {
			t.Fatalf("on a cluster with no build release: err=%v, applied=%q\n%s", r.err, r.applied, r.out)
		}
	})
}

// Each install path runs the check before its core sync.
func TestTheRunnerCheckRunsBeforeTheCoreSync(t *testing.T) {
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(repoRoot(), rel)) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	var tf struct {
		Tasks map[string]struct {
			Cmds []any `json:"cmds"`
		} `json:"tasks"`
	}
	if err := yaml.Unmarshal([]byte(read("taskfiles/staging.yml")), &tf); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, c := range tf.Tasks["platform"].Cmds {
		if s, ok := c.(string); ok {
			script += s + "\n"
		}
	}
	check := strings.Index(script, "clone-runner-check.sh build infra/helmfile/environments/staging.yaml")
	core := strings.Index(script, "-f infra/helmfile/core.helmfile.yaml.gotmpl")
	if check < 0 || core < 0 || check > core {
		t.Errorf("staging:platform runs the runner check at %d and the core sync at %d; want the check first", check, core)
	}
	// preprod runs the check inside sync.sh (TestPreprodSyncChecksTheRunnerBeforeEverySyncOfTheAPI).
}
