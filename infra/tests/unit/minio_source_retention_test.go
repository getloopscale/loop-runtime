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

// A build's source lives in loop-runtime-builds under its digest, and a redeploy of a
// retained build downloads it again, however old the build is. The API collects those
// archives by reference (sourcearchive.Collector). An age rule on the bucket would delete
// the source of a build the platform still offers to redeploy, so the lifecycle job must
// leave that bucket with no rule, and the dependency cache, in a bucket of its own, with a
// 30-day expiry. The job runs here with a stand-in mc that keeps each bucket's rules in a
// file and answers like mc: a bucket with no lifecycle configuration is an error whose
// code is NoSuchLifecycleConfiguration, which the job must tell apart from a real failure.

const fakeMC = `#!/bin/sh
state="$FAKE_STATE"
bucket=""; for a in "$@"; do case "$a" in local/*) bucket="${a#local/}" ;; esac; done
case "$1 $2 $3" in
  "ilm rule ls")
    if [ -n "$FAKE_LS_ERROR" ]; then echo "mc: <ERROR> $FAKE_LS_ERROR"; exit 1; fi
    if [ -s "$state/$bucket" ]; then
      printf '{"status":"success","config":{"Rules":[%s]}}\n' "$(paste -sd, "$state/$bucket")"; exit 0
    fi
    echo '{"status":"error","error":{"cause":{"error":{"Code":"NoSuchLifecycleConfiguration","Message":"The lifecycle configuration does not exist"}}}}'
    exit 1 ;;
  "ilm rule rm")
    if [ -n "$FAKE_RM_FAIL" ]; then echo "mc: <ERROR> Access Denied."; exit 1; fi
    [ -n "$FAKE_RM_NOOP" ] || rm -f "$state/$bucket"
    exit 0 ;;
  "ilm rule add")
    days=""; prev=""; for a in "$@"; do [ "$prev" = "--expire-days" ] && days="$a"; prev="$a"; done
    [ -n "$FAKE_ADD_DAYS" ] && days="$FAKE_ADD_DAYS"
    echo "{\"Expiration\":{\"Days\":$days}}" >>"$state/$bucket"
    exit 0 ;;
esac
exit 0
`

func lifecycleScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helm", "minio", "lifecycle-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Command []string `json:"command"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	if len(job.Spec.Template.Spec.Containers) != 1 || len(job.Spec.Template.Spec.Containers[0].Command) != 3 {
		t.Fatalf("the lifecycle job runs %+v, want one container with sh -c <script>", job.Spec.Template.Spec.Containers)
	}
	return job.Spec.Template.Spec.Containers[0].Command[2]
}

type lifecycleRun struct {
	out   string
	err   error
	rules map[string]string
}

func runLifecycle(t *testing.T, before map[string]string, env ...string) lifecycleRun {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	for bucket, rules := range before {
		if err := os.WriteFile(filepath.Join(state, bucket), []byte(rules), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"mc": fakeMC, "sleep": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	// The image is Alpine, whose sh is BusyBox ash; bash runs the same POSIX script with pipefail.
	run := exec.Command("bash", "-c", lifecycleScript(t))
	run.Env = append(os.Environ(), append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "HOME=" + dir,
		"FAKE_STATE=" + state, "MINIO_ROOT_USER=u", "MINIO_ROOT_PASSWORD=p"}, env...)...)
	out, err := run.CombinedOutput()
	rules := map[string]string{}
	for _, bucket := range []string{"loop-runtime-builds", "loop-runtime-build-cache"} {
		if b, err := os.ReadFile(filepath.Join(state, bucket)); err == nil { //nolint:gosec // inside the test's directory
			rules[bucket] = strings.TrimSpace(string(b))
		}
	}
	return lifecycleRun{out: string(out), err: err, rules: rules}
}

const oldSourceRule = `{"Expiration":{"Days":30}}`

func TestTheMinioLifecycleNeverExpiresBuildSources(t *testing.T) {
	t.Run("removes the age rule an earlier job left on the sources", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule})
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != "" {
			t.Fatalf("loop-runtime-builds keeps %s", r.rules["loop-runtime-builds"])
		}
		if r.rules["loop-runtime-build-cache"] != `{"Expiration":{"Days":30}}` {
			t.Fatalf("loop-runtime-build-cache has %q, want one 30-day rule", r.rules["loop-runtime-build-cache"])
		}
	})
	t.Run("passes on a sources bucket with no rule and keeps one cache rule on a rerun", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": `{"Expiration":{"Days":30}}`})
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-build-cache"] != `{"Expiration":{"Days":30}}` {
			t.Fatalf("loop-runtime-build-cache has %q after a rerun, want one 30-day rule", r.rules["loop-runtime-build-cache"])
		}
	})
	for name, env := range map[string][]string{
		"fails when the rules cannot be read":            {"FAKE_LS_ERROR=Access Denied."},
		"fails when the old rule cannot be removed":      {"FAKE_RM_FAIL=1"},
		"fails when the old rule is still there after":   {"FAKE_RM_NOOP=1"},
		"fails when the cache rule is not the one asked": {"FAKE_ADD_DAYS=7"},
	} {
		t.Run(name, func(t *testing.T) {
			r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule}, env...)
			if r.err == nil {
				t.Fatalf("the lifecycle job succeeded:\n%s", r.out)
			}
		})
	}
}

// The install waits for the job and fails when it does, so a lifecycle that was not
// applied is not reported as installed.
func TestTheCoreInstallWaitsForTheMinioLifecycleJob(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "infra.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var tf struct {
		Tasks map[string]struct {
			Cmds []any `json:"cmds"`
		} `json:"tasks"`
	}
	if err := yaml.Unmarshal(raw, &tf); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, c := range tf.Tasks["infra:install:core"].Cmds {
		if cmd, _ := c.(string); strings.Contains(cmd, "lifecycle-job.yaml") {
			script += strings.ReplaceAll(cmd, "{{.CORE_CONTEXT}}", "core") + "\n"
		}
	}
	for state, wantOK := range map[string]bool{"Complete": true, "Failed": false} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			stubs := map[string]string{
				"kubectl": lifecycleKubectl(filepath.Join(dir, "calls"), filepath.Join(dir, "applied")),
				"helm":    "#!/bin/sh\nprintf '%s' '{\"mcImage\":{\"repository\":\"r/mc\",\"tag\":\"t\"}}'\n",
			}
			for n, body := range stubs {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
					t.Fatal(err)
				}
			}
			run := exec.Command("bash", "-c", script)
			run.Dir = repoRoot()
			run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOOP_RUNTIME_HELMFILE_ENV=standalone-multi", "FAKE_JOB="+state)
			out, err := run.CombinedOutput()
			if (err == nil) != wantOK {
				t.Fatalf("with the lifecycle Job %s the install step returned %v, want success %v\n%s", state, err, wantOK, out)
			}
		})
	}
}
