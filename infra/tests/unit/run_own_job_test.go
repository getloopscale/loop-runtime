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

// fakeJobAPI is a kubectl that keeps each Job of the namespace in a file of
// $FAKE_JOBS named after it, holding "<uid> <image> <state> <active>". Creation
// fails with AlreadyExists when the name is taken, as the API server does, and a
// raw DELETE honours the UID precondition of its body. Every call goes to
// $FAKE_JOBS/.calls.
const fakeJobAPI = `#!/bin/sh
jobs="$FAKE_JOBS"
echo "$*" >>"$jobs/.calls"
case "$*" in
  *" create -f - "*)
    manifest=$(cat)
    name=$(printf '%s' "$manifest" | yq -r '.metadata.name')
    image=$(printf '%s' "$manifest" | yq -r '.spec.template.spec.containers[0].image')
    if [ -e "$jobs/$name" ]; then
      echo "Error from server (AlreadyExists): jobs.batch \"$name\" already exists" >&2; exit 1
    fi
    n=$(ls "$jobs" | wc -l)
    echo "uid-new-$n $image ${FAKE_NEW_STATE:-Complete} 0" >"$jobs/$name"
    echo "uid-new-$n" ;;
  *" get pods -l "*)
    # FAKE_PODS is the JSON list of the pods the label selects.
    printf '%s' "${FAKE_PODS:-"{\"items\":[]}"}" ;;
  *" get jobs -l "*)
    for f in "$jobs"/*; do
      [ -e "$f" ] || continue
      set -- $(cat "$f")
      if [ "$4" -gt 0 ]; then printf '%s ' "$(basename "$f")"; fi
    done ;;
  *" get job "*)
    args="$*"
    name=$(printf '%s' "$args" | sed 's/.* get job \([^ ]*\) .*/\1/')
    [ -e "$jobs/$name" ] || { echo "Error from server (NotFound): jobs.batch \"$name\" not found" >&2; exit 1; }
    set -- $(cat "$jobs/$name")
    state=$3; [ "$state" = none ] && state=""
    case "$args" in
      *"containers[0].image"*) echo "$1 $2 $state" ;;
      *) echo "$1 $state" ;;
    esac ;;
  *" delete --raw "*)
    name=$(printf '%s' "$*" | sed 's|.*/jobs/\([^ ]*\).*|\1|')
    body=$(cat)
    echo "body $body" >>"$jobs/.calls"
    want=$(printf '%s' "$body" | jq -r '.preconditions.uid // ""')
    [ -e "$jobs/$name" ] || { echo "Error from server (NotFound)" >&2; exit 1; }
    set -- $(cat "$jobs/$name")
    if [ -n "$want" ] && [ "$want" != "$1" ]; then echo "Error from server (Conflict): precondition failed" >&2; exit 1; fi
    rm -f "$jobs/$name" ;;
  *" delete job "*)
    name=$(printf '%s' "$*" | sed 's/.* delete job \([^ ]*\).*/\1/')
    rm -f "$jobs/$name" ;;
  *" logs "*) echo "logs" ;;
  *) echo "unexpected kubectl $*" >&2; exit 1 ;;
esac
`

const ownJobManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: minio-lifecycle-setup
  labels:
    app.kubernetes.io/component: lifecycle
spec:
  template:
    spec:
      containers:
        - name: c
          image: img:1
`

type ownJobRun struct {
	err   error
	out   string
	calls string
	jobs  map[string]string
}

// runOwnJob runs run-own-job.sh with the Jobs already in the namespace.
func runOwnJob(t *testing.T, existing map[string]string, env ...string) ownJobRun {
	t.Helper()
	dir := t.TempDir()
	jobs := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobs, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, line := range existing {
		if err := os.WriteFile(filepath.Join(jobs, name), []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"kubectl": fakeJobAPI, "sleep": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	run := exec.Command("bash", filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "run-own-job.sh"), "core", "ns", "img:1")
	run.Stdin = strings.NewReader(ownJobManifest)
	run.Env = append(os.Environ(), append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "FAKE_JOBS=" + jobs, "OWN_JOB_ATTEMPTS=3"}, env...)...)
	out, err := run.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(jobs, ".calls")) //nolint:gosec // inside the test's directory
	left := map[string]string{}
	entries, _ := os.ReadDir(jobs)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			b, _ := os.ReadFile(filepath.Join(jobs, e.Name())) //nolint:gosec // inside the test's directory
			left[e.Name()] = strings.TrimSpace(string(b))
		}
	}
	return ownJobRun{err: err, out: string(out), calls: string(calls), jobs: left}
}

// Two runs that change the same thing never overlap. The Job's name is the lock:
// the API server creates one Job of a name, so a second run finds the first's
// Job, even one still pending with no active pod, and refuses to start.
func TestARunRefusesToStartWhileTheJobOfAnotherRunHasNotFinished(t *testing.T) {
	for state, line := range map[string]string{
		"pending": "uid-other img:1 none 0",
		"running": "uid-other img:1 none 1",
	} {
		t.Run(state, func(t *testing.T) {
			r := runOwnJob(t, map[string]string{"minio-lifecycle-setup": line})
			if r.err == nil {
				t.Fatalf("a run started beside a %s Job of another run:\n%s", state, r.out)
			}
			if len(r.jobs) != 1 || r.jobs["minio-lifecycle-setup"] != line {
				t.Fatalf("the Jobs are now %v, want only the other run's, untouched", r.jobs)
			}
		})
	}
}

// A finished Job of an earlier run is removed, by its UID, and the run goes on.
func TestARunReplacesTheFinishedJobOfAnEarlierRun(t *testing.T) {
	for _, state := range []string{"Complete", "Failed"} {
		t.Run(state, func(t *testing.T) {
			r := runOwnJob(t, map[string]string{"minio-lifecycle-setup": "uid-old img:0 " + state + " 0"})
			if r.err != nil {
				t.Fatalf("run-own-job: %v\n%s", r.err, r.out)
			}
			if !strings.Contains(r.calls, `"uid":"uid-old"`) {
				t.Fatalf("the earlier Job was not removed by its UID:\n%s", r.calls)
			}
		})
	}
}

// The run deletes its own Job by UID, never by name: a Job that took the name
// meanwhile is not removed.
func TestARunDeletesItsJobByItsUID(t *testing.T) {
	r := runOwnJob(t, nil)
	if r.err != nil {
		t.Fatalf("run-own-job: %v\n%s", r.err, r.out)
	}
	if strings.Contains(r.calls, " delete job ") || !strings.Contains(r.calls, `"preconditions":{"uid":"uid-new-`) {
		t.Fatalf("the Job was not deleted with a UID precondition:\n%s", r.calls)
	}
	if len(r.jobs) != 0 {
		t.Fatalf("Jobs left: %v", r.jobs)
	}
}

// A pod of the Job's name that has not ended still runs the script, even when
// its Job is Failed or gone: one being deleted runs until its grace period
// ends, and with backoffLimit 0 its Job is Failed meanwhile. A run refuses to
// start beside it, and leaves the Jobs as they are.
func TestARunRefusesToStartWhileAPodOfTheJobStillRuns(t *testing.T) {
	terminating := `{"items":[{"metadata":{"name":"minio-lifecycle-setup-x","deletionTimestamp":"2026-12-22T00:00:00Z"},"status":{"phase":"Running"}}]}`
	for name, existing := range map[string]map[string]string{
		"its Job failed":  {"minio-lifecycle-setup": "uid-old img:1 Failed 0"},
		"its Job is gone": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := runOwnJob(t, existing, "FAKE_PODS="+terminating)
			if r.err == nil || !strings.Contains(r.out, "minio-lifecycle-setup-x") {
				t.Fatalf("a run started beside a pod still running the job: %v\n%s", r.err, r.out)
			}
			if strings.Contains(r.calls, " create -f - ") || strings.Contains(r.calls, " delete --raw ") {
				t.Fatalf("the run changed the Jobs:\n%s", r.calls)
			}
		})
	}
	t.Run("a pod that ended does not stop it", func(t *testing.T) {
		ended := `{"items":[{"metadata":{"name":"minio-lifecycle-setup-y"},"status":{"phase":"Failed"}}]}`
		r := runOwnJob(t, map[string]string{"minio-lifecycle-setup": "uid-old img:1 Failed 0"}, "FAKE_PODS="+ended)
		if r.err != nil {
			t.Fatalf("run-own-job: %v\n%s", r.err, r.out)
		}
	})
}

// The lifecycle job runs its pod once: a retry or a restart in place would run
// the script a second time while the installer may already run another.
func TestTheMinioLifecycleJobRunsItsPodOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helm", "minio", "lifecycle-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var job struct {
		Spec struct {
			BackoffLimit *int `json:"backoffLimit"`
			Parallelism  *int `json:"parallelism"`
			Template     struct {
				Spec struct {
					RestartPolicy string `json:"restartPolicy"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Fatalf("backoffLimit is %v, want 0", job.Spec.BackoffLimit)
	}
	if job.Spec.Parallelism == nil || *job.Spec.Parallelism != 1 {
		t.Fatalf("parallelism is %v, want 1", job.Spec.Parallelism)
	}
	if job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatalf("restartPolicy is %q, want Never", job.Spec.Template.Spec.RestartPolicy)
	}
}
