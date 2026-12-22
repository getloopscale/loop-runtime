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
    # FAKE_LS_JSON=<bucket> <answer>: mc answers that for the bucket.
    if [ -n "$FAKE_LS_JSON" ] && [ "${FAKE_LS_JSON%% *}" = "$bucket" ]; then echo "${FAKE_LS_JSON#* }"; exit 0; fi
    # FAKE_WRITE_AFTER_LS=<bucket> <rule>: another writer adds the rule to that
    # bucket right after the first read of it.
    if [ -n "$FAKE_WRITE_AFTER_LS" ] && [ "${FAKE_WRITE_AFTER_LS%% *}" = "$bucket" ] && [ ! -e "$state/.wrote" ]; then
      touch "$state/.wrote"
      out=$( [ -s "$state/$bucket" ] && printf '{"status":"success","config":{"Rules":[%s]}}' "$(paste -sd, "$state/$bucket")" )
      { [ -s "$state/$bucket" ] && cat "$state/$bucket" && echo; printf '%s\n' "${FAKE_WRITE_AFTER_LS#* }"; } | grep -v '^$' >"$state/.next"
      mv "$state/.next" "$state/$bucket"
      if [ -n "$out" ]; then echo "$out"; exit 0; fi
      echo '{"status":"error","error":{"cause":{"error":{"Code":"NoSuchLifecycleConfiguration","Message":"The lifecycle configuration does not exist"}}}}'
      exit 1
    fi
    if [ -s "$state/$bucket" ]; then
      printf '{"status":"success","config":{"Rules":[%s]}}\n' "$(paste -sd, "$state/$bucket")"; exit 0
    fi
    echo '{"status":"error","error":{"cause":{"error":{"Code":"NoSuchLifecycleConfiguration","Message":"The lifecycle configuration does not exist"}}}}'
    exit 1 ;;
esac
case "$1 $2" in
  "ilm import")
    if [ -n "$FAKE_IMPORT_FAIL" ]; then echo "mc: <ERROR> Access Denied."; exit 1; fi
    [ -n "$FAKE_IMPORT_NOOP" ] && exit 0
    cfg=$(cat)
    [ -n "$FAKE_IMPORT_DAYS" ] && cfg=$(printf '%s' "$cfg" | sed "s/\"Days\":30/\"Days\":$FAKE_IMPORT_DAYS/")
    [ -n "$FAKE_IMPORT_ALTER_FOREIGN" ] && cfg=$(printf '%s' "$cfg" | sed 's/"DaysAfterInitiation":7/"DaysAfterInitiation":1/')
    printf '%s' "$cfg" | jq -c '.Rules[]' >"$state/$bucket"
    echo "import $bucket" >>"$state/.writes"
    # FAKE_WRITE_AFTER_IMPORT=<bucket> <rule>: another writer adds the rule to that
    # bucket right after the job's write.
    if [ -n "$FAKE_WRITE_AFTER_IMPORT" ] && [ "${FAKE_WRITE_AFTER_IMPORT%% *}" = "$bucket" ]; then
      printf '%s\n' "${FAKE_WRITE_AFTER_IMPORT#* }" >>"$state/$bucket"
    fi
    exit 0 ;;
  "alias set"|"mb --ignore-existing") exit 0 ;;
esac
echo "unexpected mc $*" >&2
exit 1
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
	out    string
	err    error
	rules  map[string]string
	writes string // one "import <bucket>" line per configuration the job wrote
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
	writes, _ := os.ReadFile(filepath.Join(state, ".writes")) //nolint:gosec // inside the test's directory
	return lifecycleRun{out: string(out), err: err, rules: rules, writes: strings.TrimSpace(string(writes))}
}

// oldSourceRule is the age rule an earlier job added on the sources bucket with
// mc ilm rule add --expire-days 30, under an id mc made up.
const oldSourceRule = `{"ID":"cu0vtq1onhfr8e4kbshg","Status":"Enabled","Expiration":{"Days":30}}`

// adminSourceRule is an operator's rule with exactly the content of the old one,
// under an id of its own: nothing tells the two apart but who wrote them.
const adminSourceRule = `{"Expiration":{"Days":30},"ID":"admin-30","Status":"Enabled"}`

// cacheRule is the one rule the runtime keeps on the cache bucket.
const cacheRule = `{"Expiration":{"Days":30},"Filter":{"Prefix":""},"ID":"loop-runtime-cache-expiry","Status":"Enabled"}`

// abortRule is a rule that removes no current object, such as one an operator set
// to clean incomplete uploads.
const abortRule = `{"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":7},"Filter":{"Prefix":""},"ID":"abort-incomplete-multipart-uploads","Status":"Enabled"}`

// The platform owns the lifecycle configuration of both buckets: loop-runtime-builds
// has no rule and loop-runtime-build-cache exactly the job's. The job never decides
// whose a rule is. Any other state stops it before it writes anything, and it names
// the rules it found; it writes only the cache bucket's first configuration.
func TestTheMinioLifecycleOwnsBothBuckets(t *testing.T) {
	t.Run("writes the cache rule on a fresh install and nothing on the sources", func(t *testing.T) {
		r := runLifecycle(t, nil)
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != "" || r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("rules %v, want none on the sources and %s on the cache", r.rules, cacheRule)
		}
		if r.writes != "import loop-runtime-build-cache" {
			t.Fatalf("the job wrote %q, want the cache bucket once", r.writes)
		}
	})
	t.Run("writes nothing on a rerun", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": cacheRule})
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.writes != "" || r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("the rerun wrote %q and left %v", r.writes, r.rules)
		}
	})
	for name, before := range map[string]map[string]string{
		"one rule on the sources with the content of the old one": {"loop-runtime-builds": adminSourceRule},
		"the old rule itself":                                        {"loop-runtime-builds": oldSourceRule},
		"a rule on the sources that expires nothing":                 {"loop-runtime-builds": abortRule},
		"another rule beside the cache rule":                         {"loop-runtime-build-cache": cacheRule + "\n" + abortRule},
		"the cache rule with another expiry":                         {"loop-runtime-build-cache": strings.Replace(cacheRule, `"Days":30`, `"Days":7`, 1)},
		"a rule of someone else on the cache only":                   {"loop-runtime-build-cache": adminSourceRule},
		"a rule on the sources and the cache bucket not written yet": {"loop-runtime-builds": abortRule, "loop-runtime-build-cache": ""},
	} {
		t.Run("stops on "+name, func(t *testing.T) {
			r := runLifecycle(t, before)
			if r.err == nil {
				t.Fatalf("the job passed:\n%s", r.out)
			}
			if r.writes != "" {
				t.Fatalf("the job wrote %q before it stopped", r.writes)
			}
			for bucket, rules := range before {
				if r.rules[bucket] != rules {
					t.Fatalf("%s has %q, want it left as %q", bucket, r.rules[bucket], rules)
				}
				for _, id := range []string{"admin-30", "cu0vtq1onhfr8e4kbshg", "abort-incomplete-multipart-uploads"} {
					if strings.Contains(rules, id) && !strings.Contains(r.out, id) {
						t.Fatalf("the job did not name %s:\n%s", id, r.out)
					}
				}
			}
		})
	}
	t.Run("passes once the operator removed the rule it named", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": ""})
		if r.err != nil || r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("lifecycle job: %v, rules %v\n%s", r.err, r.rules, r.out)
		}
	})
}

// Two runs of the same job write the same configuration, so a run that read the
// cache bucket empty and writes after another run wrote it leaves the same rule. A
// write by anyone else that lands after the job's own, on either bucket, fails the
// job when it reads the buckets back.
func TestTheMinioLifecycleRunsAgainstOtherWriters(t *testing.T) {
	t.Run("a second run of the job between the read and the write", func(t *testing.T) {
		r := runLifecycle(t, nil, "FAKE_WRITE_AFTER_LS=loop-runtime-build-cache "+cacheRule)
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("loop-runtime-build-cache has %q, want %s", r.rules["loop-runtime-build-cache"], cacheRule)
		}
	})
	t.Run("a rule added to the cache after the write", func(t *testing.T) {
		r := runLifecycle(t, nil, "FAKE_WRITE_AFTER_IMPORT=loop-runtime-build-cache "+abortRule)
		if r.err == nil || !strings.Contains(r.out, "abort-incomplete-multipart-uploads") {
			t.Fatalf("the job passed with a rule added after its write: %v\n%s", r.err, r.out)
		}
	})
	t.Run("a rule added to the sources while the job ran", func(t *testing.T) {
		r := runLifecycle(t, nil, "FAKE_WRITE_AFTER_LS=loop-runtime-builds "+adminSourceRule)
		if r.err == nil || !strings.Contains(r.out, "admin-30") {
			t.Fatalf("the job passed with a rule added to the sources: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != adminSourceRule {
			t.Fatalf("loop-runtime-builds has %q, want the rule left", r.rules["loop-runtime-builds"])
		}
	})
}

// A successful answer that does not hold the rules is not an empty configuration.
func TestTheMinioLifecycleRefusesAnAnswerWithoutRules(t *testing.T) {
	for name, answer := range map[string]string{
		"no config":        `{"status":"success"}`,
		"rules not a list": `{"status":"success","config":{"Rules":{}}}`,
		"not success":      `{"status":"error","config":{"Rules":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := runLifecycle(t, nil, "FAKE_LS_JSON=loop-runtime-builds "+answer)
			if r.err == nil || !strings.Contains(r.out, "loop-runtime-builds") {
				t.Fatalf("the job read %s as a configuration:\n%s", answer, r.out)
			}
		})
	}
}

func TestTheMinioLifecycleFailsWhenItsWriteDoesNotLand(t *testing.T) {
	for name, env := range map[string]string{
		"the rules cannot be read":            "FAKE_LS_ERROR=Access Denied.",
		"the cache rule cannot be written":    "FAKE_IMPORT_FAIL=1",
		"the cache rule is not written":       "FAKE_IMPORT_NOOP=1",
		"the cache rule is not the one asked": "FAKE_IMPORT_DAYS=7",
	} {
		t.Run(name, func(t *testing.T) {
			if r := runLifecycle(t, nil, env); r.err == nil {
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
