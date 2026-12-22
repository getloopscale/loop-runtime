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
  "ilm rule rm")
    if [ -n "$FAKE_RM_FAIL" ]; then echo "mc: <ERROR> Access Denied."; exit 1; fi
    [ -n "$FAKE_RM_NOOP" ] || rm -f "$state/$bucket"
    exit 0 ;;
esac
case "$1 $2" in
  "ilm import")
    if [ -n "$FAKE_IMPORT_FAIL" ]; then echo "mc: <ERROR> Access Denied."; exit 1; fi
    [ -n "$FAKE_IMPORT_NOOP" ] && exit 0
    cfg=$(cat)
    [ -n "$FAKE_IMPORT_DAYS" ] && cfg=$(printf '%s' "$cfg" | sed "s/\"Days\":30/\"Days\":$FAKE_IMPORT_DAYS/")
    [ -n "$FAKE_IMPORT_ALTER_FOREIGN" ] && cfg=$(printf '%s' "$cfg" | sed 's/"DaysAfterInitiation":7/"DaysAfterInitiation":1/')
    printf '%s' "$cfg" | jq -c '.Rules[]' >"$state/$bucket"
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

// oldSourceRule is the age rule an earlier job added on the sources bucket with
// mc ilm rule add --expire-days 30, under an id mc made up.
const oldSourceRule = `{"ID":"cu0vtq1onhfr8e4kbshg","Status":"Enabled","Expiration":{"Days":30}}`

// cacheRule is the one rule the runtime keeps on the cache bucket.
const cacheRule = `{"Expiration":{"Days":30},"Filter":{"Prefix":""},"ID":"loop-runtime-cache-expiry","Status":"Enabled"}`

// foreignAbortRule is a rule the runtime does not manage, such as one an operator
// set to clean incomplete uploads: the job keeps it.
const foreignAbortRule = `{"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":7},"Filter":{"Prefix":""},"ID":"abort-incomplete-multipart-uploads","Status":"Enabled"}`

// adminSizeRule is an operator's rule that expires large objects after 30 days. It
// has the fields of the rule an earlier job added, and a filter of its own.
const adminSizeRule = `{"Expiration":{"Days":30},"Filter":{"ObjectSizeGreaterThan":1048576},"ID":"admin-large-objects","Status":"Enabled"}`

// declared writes the operators' rules of each bucket where the job reads the
// ConfigMap minio-lifecycle-rules, and returns the setting that points it there.
func declared(t *testing.T, rules map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for bucket, list := range rules {
		if err := os.WriteFile(filepath.Join(dir, bucket+".json"), []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return "LIFECYCLE_RULES_DIR=" + dir
}

// adminCacheExpiry is an operator's rule on the cache bucket with exactly the
// content of the rule an earlier job added to the sources bucket, under an id of
// its own.
const adminCacheExpiry = `{"Expiration":{"Days":30},"ID":"admin-cache-30","Status":"Enabled"}`

// The job is the one writer of the two buckets' rules: it writes its own and the
// ones operators declared, and stops, writing nothing, on a rule that is neither.
// It owns a rule by its id, never by its content.
func TestTheMinioLifecycleManagesOnlyTheRulesItNames(t *testing.T) {
	t.Run("keeps a declared rule on the cache bucket with the content of the old one", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": adminCacheExpiry},
			declared(t, map[string]string{"loop-runtime-build-cache": "[" + adminCacheExpiry + "]"}))
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if want := adminCacheExpiry + "\n" + cacheRule; r.rules["loop-runtime-build-cache"] != want {
			t.Fatalf("loop-runtime-build-cache has %q, want %q", r.rules["loop-runtime-build-cache"], want)
		}
	})
	t.Run("stops on an undeclared rule with the content of the old one and leaves it", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": adminCacheExpiry})
		if r.err == nil || !strings.Contains(r.out, "admin-cache-30") || !strings.Contains(r.out, "minio-lifecycle-rules") {
			t.Fatalf("the job did not stop on an undeclared rule: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-build-cache"] != adminCacheExpiry {
			t.Fatalf("loop-runtime-build-cache has %q, want the operator's rule left alone", r.rules["loop-runtime-build-cache"])
		}
	})
	t.Run("writes neither bucket when the second one stops the job", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule, "loop-runtime-build-cache": adminCacheExpiry})
		if r.err == nil {
			t.Fatalf("the job passed with an undeclared rule on the cache:\n%s", r.out)
		}
		if r.rules["loop-runtime-builds"] != oldSourceRule {
			t.Fatalf("loop-runtime-builds has %q, want it left as it was when the job stopped", r.rules["loop-runtime-builds"])
		}
	})
	t.Run("keeps a declared rule whose id starts like the job's", func(t *testing.T) {
		named := `{"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":3},"Filter":{"Prefix":""},"ID":"loop-runtime-operator-abort","Status":"Enabled"}`
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": named, "loop-runtime-builds": named},
			declared(t, map[string]string{"loop-runtime-build-cache": "[" + named + "]", "loop-runtime-builds": "[" + named + "]"}))
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != named {
			t.Fatalf("loop-runtime-builds has %q, want %s", r.rules["loop-runtime-builds"], named)
		}
		if want := named + "\n" + cacheRule; r.rules["loop-runtime-build-cache"] != want {
			t.Fatalf("loop-runtime-build-cache has %q, want %q", r.rules["loop-runtime-build-cache"], want)
		}
	})
	t.Run("writes a declared rule that is not on the bucket yet", func(t *testing.T) {
		r := runLifecycle(t, nil, declared(t, map[string]string{"loop-runtime-builds": "[" + foreignAbortRule + "]"}))
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != foreignAbortRule {
			t.Fatalf("loop-runtime-builds has %q, want the declared %s", r.rules["loop-runtime-builds"], foreignAbortRule)
		}
	})
	t.Run("refuses a declared rule that expires part of the sources", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": adminSizeRule},
			declared(t, map[string]string{"loop-runtime-builds": "[" + adminSizeRule + "]"}))
		if r.err == nil || !strings.Contains(r.out, "admin-large-objects") {
			t.Fatalf("the job accepted a rule that expires sources: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != adminSizeRule {
			t.Fatalf("loop-runtime-builds has %q, want the operator's rule left", r.rules["loop-runtime-builds"])
		}
	})
	t.Run("stops on two rules on the sources bucket that look like the old one", func(t *testing.T) {
		twin := `{"ID":"another-30-day-rule","Status":"Enabled","Expiration":{"Days":30}}`
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule + "\n" + twin})
		if r.err == nil || !strings.Contains(r.out, "another-30-day-rule") {
			t.Fatalf("the job chose between two rules that look like the old one: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != oldSourceRule+"\n"+twin {
			t.Fatalf("loop-runtime-builds has %q, want both rules left", r.rules["loop-runtime-builds"])
		}
	})
}

// Two runs of the job at once read the same rules and write the same
// configuration: the second either finds it written or refuses a configuration
// that changed under it. No declared rule is lost either way.
func TestTwoMinioLifecycleRunsAtOnceLeaveTheDeclaredRules(t *testing.T) {
	for range 5 {
		dir := t.TempDir()
		state := filepath.Join(dir, "state")
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "loop-runtime-builds"), []byte(oldSourceRule), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{"mc": fakeMC, "sleep": "#!/bin/sh\nexit 0\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
				t.Fatal(err)
			}
		}
		decl := declared(t, map[string]string{"loop-runtime-build-cache": "[" + foreignAbortRule + "]"})
		runs := make([]*exec.Cmd, 2)
		for i := range runs {
			runs[i] = exec.Command("bash", "-c", lifecycleScript(t))
			runs[i].Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "HOME="+dir,
				"FAKE_STATE="+state, "MINIO_ROOT_USER=u", "MINIO_ROOT_PASSWORD=p", decl)
			if err := runs[i].Start(); err != nil {
				t.Fatal(err)
			}
		}
		for _, run := range runs {
			_ = run.Wait() // one may refuse a configuration that changed under it
		}
		builds, _ := os.ReadFile(filepath.Join(state, "loop-runtime-builds"))     //nolint:gosec // inside the test's directory
		cache, _ := os.ReadFile(filepath.Join(state, "loop-runtime-build-cache")) //nolint:gosec // inside the test's directory
		if strings.TrimSpace(string(builds)) != "" {
			t.Fatalf("loop-runtime-builds keeps %s after two runs", builds)
		}
		if !strings.Contains(string(cache), "abort-incomplete-multipart-uploads") {
			t.Fatalf("loop-runtime-build-cache lost the declared rule after two runs: %s", cache)
		}
	}
}

// The configuration is written whole, so a rule another writer adds while the job
// runs would be lost: the job refuses to write over a configuration that changed
// since it read it.
func TestTheMinioLifecycleRefusesAConfigurationThatChangedWhileItRan(t *testing.T) {
	for _, bucket := range []string{"loop-runtime-builds", "loop-runtime-build-cache"} {
		t.Run(bucket, func(t *testing.T) {
			r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule},
				"FAKE_WRITE_AFTER_LS="+bucket+" "+foreignAbortRule)
			if r.err == nil {
				t.Fatalf("the job wrote over a configuration that changed:\n%s", r.out)
			}
			if !strings.Contains(r.rules[bucket], "abort-incomplete-multipart-uploads") {
				t.Fatalf("%s lost the rule another writer added: %q", bucket, r.rules[bucket])
			}
		})
	}
}

// A declared rule is checked whole after the write: one that comes back changed
// under the same id fails the job.
func TestTheMinioLifecycleChecksTheKeptRulesWhole(t *testing.T) {
	r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": foreignAbortRule}, "FAKE_IMPORT_ALTER_FOREIGN=1",
		declared(t, map[string]string{"loop-runtime-build-cache": "[" + foreignAbortRule + "]"}))
	if r.err == nil {
		t.Fatalf("the job passed with a kept rule changed under its id:\n%s", r.out)
	}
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

func TestTheMinioLifecycleNeverExpiresBuildSources(t *testing.T) {
	t.Run("removes the age rule an earlier job left on the sources", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": oldSourceRule})
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != "" {
			t.Fatalf("loop-runtime-builds keeps %s", r.rules["loop-runtime-builds"])
		}
		if r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("loop-runtime-build-cache has %q, want %s", r.rules["loop-runtime-build-cache"], cacheRule)
		}
	})
	t.Run("passes on a sources bucket with no rule and keeps one cache rule on a rerun", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{"loop-runtime-build-cache": cacheRule})
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-build-cache"] != cacheRule {
			t.Fatalf("loop-runtime-build-cache has %q after a rerun, want %s", r.rules["loop-runtime-build-cache"], cacheRule)
		}
	})
	t.Run("keeps the declared rules on both buckets", func(t *testing.T) {
		r := runLifecycle(t, map[string]string{
			"loop-runtime-builds":      foreignAbortRule + "\n" + oldSourceRule,
			"loop-runtime-build-cache": foreignAbortRule + "\n" + `{"Expiration":{"Days":7},"Filter":{"Prefix":""},"ID":"loop-runtime-cache-expiry","Status":"Enabled"}`,
		}, declared(t, map[string]string{
			"loop-runtime-builds": "[" + foreignAbortRule + "]", "loop-runtime-build-cache": "[" + foreignAbortRule + "]",
		}))
		if r.err != nil {
			t.Fatalf("lifecycle job: %v\n%s", r.err, r.out)
		}
		if r.rules["loop-runtime-builds"] != foreignAbortRule {
			t.Fatalf("loop-runtime-builds has %q, want only %s", r.rules["loop-runtime-builds"], foreignAbortRule)
		}
		if want := foreignAbortRule + "\n" + cacheRule; r.rules["loop-runtime-build-cache"] != want {
			t.Fatalf("loop-runtime-build-cache has %q, want %q", r.rules["loop-runtime-build-cache"], want)
		}
	})
	t.Run("refuses a rule it does not manage that expires the sources", func(t *testing.T) {
		foreignExpiry := `{"Expiration":{"Days":90},"Filter":{"Prefix":"team-1/"},"ID":"operator-expiry","Status":"Enabled"}`
		r := runLifecycle(t, map[string]string{"loop-runtime-builds": foreignExpiry})
		if r.err == nil || !strings.Contains(r.out, "operator-expiry") {
			t.Fatalf("the job accepted a rule that expires sources: %v\n%s", r.err, r.out)
		}
	})
	for name, env := range map[string][]string{
		"fails when the rules cannot be read":            {"FAKE_LS_ERROR=Access Denied."},
		"fails when the old rule cannot be removed":      {"FAKE_RM_FAIL=1"},
		"fails when the old rule is still there after":   {"FAKE_RM_NOOP=1"},
		"fails when the cache rule cannot be written":    {"FAKE_IMPORT_FAIL=1"},
		"fails when the cache rule is not written":       {"FAKE_IMPORT_NOOP=1"},
		"fails when the cache rule is not the one asked": {"FAKE_IMPORT_DAYS=7"},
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
