// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// restoreDrillCommands: k3s kubectl keeps what apply is given in $STUB/applied, answers the
// Job's status from $STUB/job-status and its logs from $STUB/job-log, and records every call.
var restoreDrillCommands = map[string]string{
	"k3s": `echo "k3s $*" >>"$STUB/calls"
while (($#)) && [[ $1 != apply && $1 != get && $1 != logs && $1 != delete ]]; do shift; done
case "${1:-}" in
  apply) cat >"$STUB/applied" ;;
  get) cat "$STUB/job-status" ;;
  logs) cat "$STUB/job-log" ;;
esac`,
	"sleep": `:`,
}

const restoreDrillRTOLine = "[drill postgres-restore] RTO 41s: base backup started 2026-12-30T03:00:04Z, 3 control rows, marker r1 replayed from WAL 000000010000000000000031"

func runRestoreDrill(t *testing.T, status string, args ...string) (clusterStub, string, string, error) {
	t.Helper()
	stub := newClusterStub(t, restoreDrillCommands, map[string]string{
		"job-status": status, "job-log": "{\"cluster\": \"platform-postgres\"}\n" + restoreDrillRTOLine + "\n",
	})
	root := t.TempDir()
	environment := filepath.Join(root, "prod-host.yaml")
	pin := "platformImages:\n  registry: \"ghcr.io/getloopscale/\"\n  tags:\n    loopruntime-ops: \"develop-abc1234@sha256:" + strings.Repeat("ab", 32) + "\"\n"
	if err := os.WriteFile(environment, []byte(pin), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join("infra", "prod-host", "restore-drill.sh")}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+stub.dir,
		"HOST_ROOT="+root, "RESTORE_DRILL_ENVIRONMENT="+environment, "RESTORE_DRILL_DEADLINE_SECONDS=1", "RESTORE_DRILL_POLL_SECONDS=0", "RESTORE_DRILL_GRACE_SECONDS=0")
	out, err := cmd.CombinedOutput()
	return stub, root, string(out), err
}

func appliedDocuments(t *testing.T, stub clusterStub) []map[string]any {
	t.Helper()
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(stub.file("applied")))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		docs = append(docs, doc)
	}
	return docs
}

func TestRestoreDrillRunsThePinnedDrillAndLogsItsRTO(t *testing.T) {
	stub, root, out, err := runRestoreDrill(t, "1/", "run")
	if err != nil {
		t.Fatalf("restore-drill.sh run: %v\n%s", err, out)
	}
	if !strings.Contains(out, restoreDrillRTOLine) {
		t.Errorf("the RTO line was not printed:\n%s", out)
	}
	logs, _ := filepath.Glob(filepath.Join(root, "var/log/loopscale-prod/restore-drill-*.log"))
	if len(logs) != 1 {
		t.Fatalf("drill logs = %v", logs)
	}
	if info, err := os.Stat(logs[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("drill log mode: %v %v", info, err)
	}
	if b, _ := os.ReadFile(logs[0]); !strings.Contains(string(b), restoreDrillRTOLine) {
		t.Errorf("the drill log holds no RTO:\n%s", b)
	}

	kinds := map[string]map[string]any{}
	for _, doc := range appliedDocuments(t, stub) {
		kinds[doc["kind"].(string)] = doc
	}
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding", "Job"} {
		if kinds[kind] == nil {
			t.Errorf("no %s applied", kind)
		}
	}
	// The script applies no Cluster, ObjectStore, Backup or ScheduledBackup: what writes to
	// the bucket stays platform-postgres's alone.
	if len(kinds) != 4 {
		t.Errorf("applied kinds = %v", kinds)
	}
	container := drillField(kinds["Job"], "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	image, _ := container["image"].(string)
	if !regexp.MustCompile(`^ghcr\.io/getloopscale/loopruntime-ops:[^@]+@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("job image = %q, want the loopruntime-ops pin of prod-host.yaml by digest", image)
	}
	args := strings.Join(drillStrings(container["args"]), " ")
	if args != "drill postgres-restore --require-control --kube-api --cluster platform-postgres --namespace loop-runtime-data-plane --timeout 20m" {
		t.Errorf("job args = %q", args)
	}
	for _, rule := range drillField(kinds["Role"], "rules").([]any) {
		for _, resource := range drillStrings(rule.(map[string]any)["resources"]) {
			if strings.Contains(resource, "secret") {
				t.Errorf("the drill's role reaches %s", resource)
			}
		}
	}
	calls := stub.calls()
	for _, cleanup := range []string{"delete job loopscale-prod-restore-drill", "delete rolebinding,role,serviceaccount loopscale-prod-restore-drill", "delete clusters.postgresql.cnpg.io platform-postgres-restore-drill"} {
		if strings.Count(calls, cleanup) != 2 {
			t.Errorf("%q ran %d times, want before and after the drill:\n%s", cleanup, strings.Count(calls, cleanup), calls)
		}
	}
}

func TestRestoreDrillFailsAndCleansUpWhenTheJobFails(t *testing.T) {
	for name, status := range map[string]string{"failed": "/1", "never finished": "/"} {
		t.Run(name, func(t *testing.T) {
			stub, _, out, err := runRestoreDrill(t, status, "run")
			if err == nil {
				t.Fatalf("restore-drill.sh succeeded with job status %q:\n%s", status, out)
			}
			if !strings.Contains(out, "the drill did not succeed") {
				t.Errorf("output:\n%s", out)
			}
			if strings.Count(stub.calls(), "delete job loopscale-prod-restore-drill") != 2 {
				t.Errorf("the job was not removed after the failure:\n%s", stub.calls())
			}
		})
	}
}

func TestRestoreDrillSeedOnlyWritesTheControlRow(t *testing.T) {
	stub, _, out, err := runRestoreDrill(t, "1/", "seed")
	if err != nil {
		t.Fatalf("restore-drill.sh seed: %v\n%s", err, out)
	}
	for _, doc := range appliedDocuments(t, stub) {
		if doc["kind"] == "Job" {
			container := drillField(doc, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
			if args := strings.Join(drillStrings(container["args"]), " "); !strings.Contains(args, "postgres-restore --seed-control --kube-api") {
				t.Errorf("seed job args = %q", args)
			}
		}
	}
}

func TestRestoreDrillRefusesAnUnknownMode(t *testing.T) {
	if _, _, out, err := runRestoreDrill(t, "1/", "restore"); err == nil || !strings.Contains(out, "usage") {
		t.Errorf("restore-drill.sh restore: %v\n%s", err, out)
	}
}

func drillField(v any, path ...string) any {
	for _, key := range path {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return v
}

func drillStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
