// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// onChangeHost stands in for the staging host under infra/staging/on-change.sh: a state
// directory, an input file, a kubectl that answers the kube-system UID the test sets for
// each context, and a step that counts its runs.
type onChangeHost struct {
	t     *testing.T
	dir   string
	state string
	env   []string
}

func newOnChangeHost(t *testing.T) *onChangeHost {
	t.Helper()
	h := &onChangeHost{t: t, dir: t.TempDir()}
	h.state = filepath.Join(h.dir, "releases")
	h.write("input.conf", "cap=64M\n")
	h.write("probe.out", "node-a\nnode-b\n")
	h.uid("core", "uid-core-1")
	writeStub(t, h.dir, "kubectl", `
ctx=""
while [ $# -gt 0 ]; do case "$1" in --context) ctx="$2"; shift 2 ;; *) shift ;; esac; done
f="`+h.dir+`/uid-$ctx"
[ -f "$f" ] || { echo "no cluster $ctx" >&2; exit 1; }
cat "$f"
`)
	writeStub(t, h.dir, "step", `echo run >>"`+h.dir+`/runs"; exit "$(cat "`+h.dir+`/step-exit" 2>/dev/null || echo 0)"`)
	h.env = append(os.Environ(),
		"STAGING_RELEASE_STATE="+h.state,
		"ON_CHANGE_KUBECTL="+filepath.Join(h.dir, "kubectl"),
		"STEP_SETTING=one",
	)
	return h
}

func (h *onChangeHost) write(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *onChangeHost) uid(ctx, uid string) { h.write("uid-"+ctx, uid) }

// run runs the step through on-change.sh with every kind of input, and returns how many
// times the step has run so far.
func (h *onChangeHost) run(extraEnv ...string) (int, string) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/on-change.sh"), "node-journald",
		"--file", filepath.Join(h.dir, "input.conf"),
		"--env", "STEP_SETTING",
		"--context", "core",
		"--probe", "cat "+filepath.Join(h.dir, "probe.out"),
		"--", filepath.Join(h.dir, "step"))
	cmd.Env = append(append([]string{}, h.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("on-change.sh: %v\n%s", err, out)
	}
	return h.runs(), string(out)
}

func (h *onChangeHost) runs() int {
	data, err := os.ReadFile(filepath.Join(h.dir, "runs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Count(string(data), "run\n")
}

func (h *onChangeHost) record() string {
	return filepath.Join(h.state, "steps", "node-journald.json")
}

func TestAStepWhoseInputsAreUnchangedDoesNotRunAgain(t *testing.T) {
	h := newOnChangeHost(t)
	if runs, out := h.run(); runs != 1 || !strings.Contains(out, "no record; running") {
		t.Fatalf("a step with no record ran %d times, want 1:\n%s", runs, out)
	}
	runs, out := h.run()
	if runs != 1 {
		t.Fatalf("the step ran again with the same inputs (%d runs):\n%s", runs, out)
	}
	if !strings.Contains(out, "inputs unchanged since") || !strings.Contains(out, "not run") {
		t.Errorf("a skipped step does not say why:\n%s", out)
	}
}

func TestAStepRunsAgainWhenAnyOfItsInputsChanges(t *testing.T) {
	changes := map[string]func(h *onChangeHost) []string{
		"file":    func(h *onChangeHost) []string { h.write("input.conf", "cap=32M\n"); return nil },
		"env":     func(*onChangeHost) []string { return []string{"STEP_SETTING=two"} },
		"probe":   func(h *onChangeHost) []string { h.write("probe.out", "node-a\nnode-c\n"); return nil },
		"context": func(h *onChangeHost) []string { h.uid("core", "uid-core-2"); return nil },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			h := newOnChangeHost(t)
			h.run()
			env := change(h)
			runs, out := h.run(env...)
			if runs != 2 || !strings.Contains(out, "inputs changed; running") {
				t.Fatalf("the step did not run after its %s input changed (%d runs):\n%s", name, runs, out)
			}
			if runs, out := h.run(env...); runs != 2 {
				t.Fatalf("the step ran again with the changed %s input unchanged since (%d runs):\n%s", name, runs, out)
			}
		})
	}
}

func TestAStepRunsAgainWhenAFileInputDisappears(t *testing.T) {
	h := newOnChangeHost(t)
	h.run()
	if err := os.Remove(filepath.Join(h.dir, "input.conf")); err != nil {
		t.Fatal(err)
	}
	if runs, out := h.run(); runs != 2 {
		t.Fatalf("the step did not run after its input file was removed (%d runs):\n%s", runs, out)
	}
}

// The monitoring CRDs are downloaded into a new temporary directory on every deploy: the
// same manifests in another directory are the same input.
func TestAFileInputIsTheSameInWhicheverDirectoryItIs(t *testing.T) {
	h := newOnChangeHost(t)
	h.run()
	moved := filepath.Join(t.TempDir(), "input.conf")
	if err := os.WriteFile(moved, []byte("cap=64M\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/on-change.sh"), "node-journald",
		"--file", moved, "--env", "STEP_SETTING", "--context", "core",
		"--probe", "cat "+filepath.Join(h.dir, "probe.out"), "--", filepath.Join(h.dir, "step"))
	cmd.Env = h.env
	if out, err := cmd.CombinedOutput(); err != nil || h.runs() != 1 {
		t.Fatalf("the same file in another directory ran the step again (%d runs, %v):\n%s", h.runs(), err, out)
	}
}

func TestAStepRunsAgainOnceItsRecordIsOlderThanTheMaximumAge(t *testing.T) {
	h := newOnChangeHost(t)
	h.run()
	var rec struct {
		Hash  string `json:"hash"`
		RanAt int64  `json:"ran_at"`
	}
	data, err := os.ReadFile(h.record())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("the record is not JSON: %v\n%s", err, data)
	}
	rec.RanAt = time.Now().Add(-2 * time.Hour).Unix()
	data, _ = json.Marshal(rec)
	if err := os.WriteFile(h.record(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if runs, out := h.run("STAGING_RELEASE_MAX_AGE=" + strconv.Itoa(3*3600)); runs != 1 {
		t.Fatalf("a record younger than the maximum age ran the step (%d runs):\n%s", runs, out)
	}
	runs, out := h.run("STAGING_RELEASE_MAX_AGE=3600")
	if runs != 2 || !strings.Contains(out, "last ran more than 3600s ago; running") {
		t.Fatalf("a record older than the maximum age did not run the step (%d runs):\n%s", runs, out)
	}
}

// The 06:00 rebuild runs the platform task without STAGING_RELEASE_STATE: every step runs,
// and what it did is not taken for what a later deploy's step would do.
func TestEveryStepRunsWhenNoStateDirectoryIsGiven(t *testing.T) {
	h := newOnChangeHost(t)
	for i := 1; i <= 2; i++ {
		if runs, out := h.run("STAGING_RELEASE_STATE="); runs != i {
			t.Fatalf("run %d without a state directory: the step ran %d times:\n%s", i, runs, out)
		}
	}
	if _, err := os.Stat(filepath.Join(h.state, "steps")); !os.IsNotExist(err) {
		t.Errorf("a run without a state directory recorded the step (%v)", err)
	}
}

func TestAFailedStepIsNotRecordedAndRunsAgain(t *testing.T) {
	h := newOnChangeHost(t)
	h.write("step-exit", "1")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/on-change.sh"), "node-journald",
		"--file", filepath.Join(h.dir, "input.conf"), "--", filepath.Join(h.dir, "step"))
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	if code := exitStatus(err); code != 1 {
		t.Fatalf("a failed step exited %d through on-change.sh, want its own 1:\n%s", code, out)
	}
	if _, err := os.Stat(h.record()); !os.IsNotExist(err) {
		t.Fatalf("a failed step was recorded (%v)", err)
	}
	h.write("step-exit", "0")
	if runs, out := h.run(); runs != 2 {
		t.Fatalf("the step that failed did not run again (%d runs):\n%s", runs, out)
	}
}

func TestAStepWhoseInputCannotBeReadRunsAndIsNotRecorded(t *testing.T) {
	unreadable := map[string]func(h *onChangeHost){
		"cluster": func(h *onChangeHost) {
			if err := os.Remove(filepath.Join(h.dir, "uid-core")); err != nil {
				h.t.Fatal(err)
			}
		},
		"probe": func(h *onChangeHost) {
			if err := os.Remove(filepath.Join(h.dir, "probe.out")); err != nil {
				h.t.Fatal(err)
			}
		},
	}
	for name, breakInput := range unreadable {
		t.Run(name, func(t *testing.T) {
			h := newOnChangeHost(t)
			h.run()
			breakInput(h)
			for want := 2; want <= 3; want++ {
				if runs, out := h.run(); runs != want || !strings.Contains(out, "an input cannot be read; running") {
					t.Fatalf("an unreadable %s input: the step ran %d times, want %d:\n%s", name, runs, want, out)
				}
			}
		})
	}
}

func TestAProbeOutputIsNeverWrittenToTheRecord(t *testing.T) {
	h := newOnChangeHost(t)
	h.write("probe.out", "token-value-that-must-stay-out\n")
	h.run()
	data, err := os.ReadFile(h.record())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "token-value") || strings.Contains(string(data), "one") {
		t.Fatalf("the record holds an input's value: %s", data)
	}
}

func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

// The deploy runs each step that found nothing to do on 915a7b197 through on-change.sh, and
// names it once.
func TestTheStagingDeploySkipsTheEnsureStepsWhoseInputsAreUnchanged(t *testing.T) {
	task := readRepoFile(t, "taskfiles", "staging.yml")
	steps := map[string]string{
		"node-journald":   `-- bash infra/staging/node-journald.sh`,
		"monitoring-crds": `-- bash infra/staging/monitoring-crds.sh apply "$crds" core build cell-0 cell-1 secrets`,
		"post-core":       `-- bash infra/helmfile/scripts/bootstrap-aws-clusters.sh post-core`,
		"broker-tokens":   `-- bash infra/helmfile/scripts/bootstrap-aws-clusters.sh broker-tokens`,
	}
	for step, command := range steps {
		gated := regexp.MustCompile(`bash infra/staging/on-change\.sh ` + regexp.QuoteMeta(step) + ` `)
		if n := len(gated.FindAllStringIndex(task, -1)); n != 1 {
			t.Errorf("taskfiles/staging.yml runs the %s step through on-change.sh %d times, want 1", step, n)
		}
		if !strings.Contains(task, command) {
			t.Errorf("taskfiles/staging.yml does not hand on-change.sh the %s command %q", step, command)
		}
	}
	for _, ungated := range []string{
		"\n        bash infra/staging/node-journald.sh\n",
		"\n      - bash infra/helmfile/scripts/bootstrap-aws-clusters.sh broker-tokens\n",
		"kubectl --context \"$ctx\" apply --server-side",
	} {
		if strings.Contains(task, ungated) {
			t.Errorf("taskfiles/staging.yml still runs a gated step on every deploy: %q", strings.TrimSpace(ungated))
		}
	}
}

func TestTheJournalCapProbeListsEveryNodeContainer(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "docker", `
case "$*" in
  *"label=io.x-k8s.kind.cluster"*"{{.ID}} {{.Names}}"*) printf 'b2 core-worker\na1 core-control-plane\n' ;;
  *) echo "unexpected docker call: $*" >&2; exit 3 ;;
esac
`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/node-journald.sh"), "nodes")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node-journald.sh nodes: %v", err)
	}
	if got, want := string(out), "a1 core-control-plane\nb2 core-worker\n"; got != want {
		t.Fatalf("node-journald.sh nodes printed %q, want the containers sorted: %q", got, want)
	}
}

func TestTheMonitoringCRDsAreNotAppliedBeforeTheyAreFetched(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `echo kubectl >>"`+bin+`/calls"`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/monitoring-crds.sh"), "apply", t.TempDir(), "core")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if exitStatus(err) != 1 || !strings.Contains(string(out), "run fetch first") {
		t.Fatalf("apply without fetched manifests exited %d, want 1 naming fetch:\n%s", exitStatus(err), out)
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); !os.IsNotExist(err) {
		t.Fatal("apply without fetched manifests called kubectl")
	}
}

// post-core and broker-tokens are skipped while the seeds they run are the same program: the
// fingerprint is the same from one build to the next and from one checkout path to another,
// and it changes when the seeds' code does.
func TestTheSeedsFingerprintChangesOnlyWithTheirCode(t *testing.T) {
	for _, tool := range []string{"go", "git", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required: %v", tool, err)
		}
	}
	copyTree := func(dst string) {
		t.Helper()
		for _, dir := range []string{"cmd/loop-runtime-ops", "pkg", "infra/scripts", "infra/helmfile/scripts"} {
			if err := os.MkdirAll(filepath.Join(dst, filepath.Dir(dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("cp", "-a", filepath.Join(repoRoot(), dir), filepath.Join(dst, dir)).CombinedOutput(); err != nil {
				t.Fatalf("copy %s: %v\n%s", dir, err, out)
			}
		}
	}
	fingerprint := func(root string) string {
		t.Helper()
		cmd := exec.Command("bash", filepath.Join(root, "infra/helmfile/scripts/bootstrap-aws-clusters.sh"), "ops-fingerprint")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ops-fingerprint in %s: %v", root, err)
		}
		return strings.TrimSpace(string(out))
	}
	a, b := t.TempDir(), t.TempDir()
	copyTree(a)
	copyTree(b)
	first := fingerprint(a)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first) {
		t.Fatalf("ops-fingerprint printed %q, want one SHA-256", first)
	}
	if other := fingerprint(b); other != first {
		t.Fatalf("the same code in another checkout has another fingerprint: %s and %s", first, other)
	}
	seed := filepath.Join(b, "cmd/loop-runtime-ops/internal/seed/broker.go")
	data, err := os.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(data), `"loop-runtime-broker-token"`, `"loop-runtime-broker-token-2"`, 1)
	if changed == string(data) {
		t.Fatal("broker.go no longer names loop-runtime-broker-token: change the edit this test makes")
	}
	if err := os.WriteFile(seed, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	if fingerprint(b) == first {
		t.Fatal("a change to a seed left the fingerprint as it was")
	}
}

// The maximum age is the one sync-changed.sh uses: the deploy after the 06:00 rebuild runs every
// step, and with six hours the first deploy six hours later ran all of them again.
func TestAStepThatRanSevenHoursAgoDoesNotRunAgain(t *testing.T) {
	h := newOnChangeHost(t)
	h.run()
	var rec struct {
		Hash  string `json:"hash"`
		RanAt int64  `json:"ran_at"`
	}
	data, err := os.ReadFile(h.record())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("the record is not JSON: %v\n%s", err, data)
	}
	rec.RanAt = time.Now().Add(-7 * time.Hour).Unix()
	data, _ = json.Marshal(rec)
	if err := os.WriteFile(h.record(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if runs, out := h.run(); runs != 1 {
		t.Fatalf("a step that ran seven hours ago ran again (%d runs):\n%s", runs, out)
	}
}

// A probe of what the step itself writes (a Secret's or a ConfigMap's resource version) changed
// with every run, so the deploy after a run ran the step again: the record keeps the inputs as
// the step left them.
func TestAStepWhoseProbeReadsWhatItWroteDoesNotRunAgain(t *testing.T) {
	h := newOnChangeHost(t)
	writeStub(t, h.dir, "step", `echo run >>"`+h.dir+`/runs"; echo "resourceVersion $(wc -l <"`+h.dir+`/runs")" >"`+h.dir+`/probe.out"`)
	h.run()
	if runs, out := h.run(); runs != 1 {
		t.Fatalf("the step ran again because its own write changed the probe (%d runs):\n%s", runs, out)
	}
}

// A probe that cannot be read until the step creates what it reads (the ConfigMaps of a rebuilt
// cluster) is recorded once the step made it readable.
func TestAStepThatMakesItsProbeReadableIsRecorded(t *testing.T) {
	h := newOnChangeHost(t)
	if err := os.Remove(filepath.Join(h.dir, "probe.out")); err != nil {
		t.Fatal(err)
	}
	writeStub(t, h.dir, "step", `echo run >>"`+h.dir+`/runs"; echo created >"`+h.dir+`/probe.out"`)
	if runs, out := h.run(); runs != 1 || !strings.Contains(out, "an input cannot be read; running") {
		t.Fatalf("an unreadable probe: the step ran %d times, want 1:\n%s", runs, out)
	}
	if runs, out := h.run(); runs != 1 {
		t.Fatalf("the step made its probe readable, but the next deploy ran it again (%d runs):\n%s", runs, out)
	}
}

// The idempotent steps that only write what their inputs say run again only when one of those
// inputs changed: the files they read, the values they render, the cluster and what it holds.
func TestTheStagingDeploySkipsTheWriteStepsWhoseInputsAreUnchanged(t *testing.T) {
	task := readRepoFile(t, "taskfiles", "staging.yml")
	steps := map[string][]string{
		"host-secrets": {
			"--file infra/staging/host-secrets.sh",
			"--file /etc/loop-runtime-staging/ghcr-pull.json", "--file /etc/loop-runtime-staging/resend.json",
			"--file /etc/loop-runtime-staging/stripe.json", "--file /etc/loop-runtime-staging/github-app.json",
			"--probe 'bash infra/staging/host-secrets.sh versions'",
			"-- bash infra/staging/host-secrets.sh\n",
		},
		"db-certificate": {
			"--file infra/staging/edge/db-certificate-secret.sh",
			"--file /var/lib/loop-runtime-edge-certificate/certificates/db.staging.getloopscale.app.crt",
			"--file /var/lib/loop-runtime-edge-certificate/certificates/db.staging.getloopscale.app.key",
			"--env EDGE_DB_HOST --env EDGE_LEGO_DIR --env DB_CERT_CONTEXT --env DB_CERT_NAMESPACE --env DB_CERT_SECRET --env DB_CERT_POOLER",
			"--context core",
			"--probe 'bash infra/staging/edge/db-certificate-secret.sh versions'",
			"-- bash infra/staging/edge/db-certificate-secret.sh\n",
		},
		"emulator-ca": {
			`--file infra/staging/emulator-ca.sh --file "$AWS_CA_BUNDLE"`,
			"--context core --probe 'bash infra/staging/emulator-ca.sh versions core'",
			`-- bash infra/staging/emulator-ca.sh core "$AWS_CA_BUNDLE"`,
		},
		"cell-middlewares": {
			"--file infra/staging/cell-middlewares.sh",
			"--context cell-0 --context cell-1",
			"--probe 'bash infra/helm/traefik/render-middlewares.sh infra/helmfile/environments/staging.yaml'",
			"--probe 'bash infra/staging/cell-middlewares.sh versions cell-0 cell-1'",
			"-- bash infra/staging/cell-middlewares.sh infra/helmfile/environments/staging.yaml cell-0 cell-1",
		},
	}
	for step, inputs := range steps {
		at := strings.Index(task, "bash infra/staging/on-change.sh "+step+" ")
		if at < 0 || strings.Count(task, "bash infra/staging/on-change.sh "+step+" ") != 1 {
			t.Errorf("taskfiles/staging.yml does not run the %s step through on-change.sh exactly once", step)
			continue
		}
		end := strings.Index(task[at:], "\n        bash ")
		if end < 0 {
			end = len(task) - at
		}
		call := strings.ReplaceAll(task[at:at+end+1], "\\\n          ", "")
		for _, input := range inputs {
			if !strings.Contains(call, input) {
				t.Errorf("the %s step's on-change.sh call lacks %q:\n%s", step, input, call)
			}
		}
	}
	for _, ungated := range []string{
		"\n        bash infra/staging/cell-middlewares.sh ",
		"\n          bash infra/staging/edge/db-certificate-secret.sh\n",
		"create configmap loopdatabases-proxy-emulator-ca",
		"for name in ghcr-pull resend stripe github-app",
	} {
		if strings.Contains(task, ungated) {
			t.Errorf("taskfiles/staging.yml still runs a gated step on every deploy: %q", strings.TrimSpace(ungated))
		}
	}
}
