// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// syncChangedHost stands in for the staging host under infra/staging/sync-changed.sh: a git
// checkout with a helmfile directory and a local chart, a helmfile whose build prints what the
// test wrote and whose sync records its arguments, a helm that lists the revisions the test
// sets, and a kubectl that answers the cluster UID the test sets.
type syncChangedHost struct {
	t        *testing.T
	checkout string
	bin      string
	state    string
	syncs    string
	env      []string
}

func newSyncChangedHost(t *testing.T) *syncChangedHost {
	t.Helper()
	h := &syncChangedHost{t: t, checkout: t.TempDir(), bin: t.TempDir()}
	h.state = filepath.Join(t.TempDir(), "releases")
	h.syncs = filepath.Join(h.bin, "syncs")
	for _, dir := range []string{"infra/helmfile", "charts/local-chart", "charts/library"} {
		if err := os.MkdirAll(filepath.Join(h.checkout, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.write("infra/helmfile/core.helmfile.yaml.gotmpl", "releases: []\n")
	h.write("charts/local-chart/Chart.yaml", "name: local-chart\ndependencies:\n  - name: library\n    repository: file://../library\n")
	h.write("charts/local-chart/values.yaml", "replicas: 1\n")
	h.write("charts/library/Chart.yaml", "name: library\n")
	h.write("charts/library/templates.tpl", "{{/* v1 */}}\n")
	h.git("init", "-q")
	h.git("add", ".")
	h.build(`
helmDefaults:
  kubeContext: core
repositories: []
releases:
  - name: local
    namespace: system
    chart: ../../charts/local-chart
    kubeContext: core
    values:
      - image: api-1
  - name: remote
    namespace: monitoring
    chart: grafana/loki
    version: 6.24.0
    kubeContext: core
    values:
      - retention: 7d
`)
	h.revisions(map[string]string{"local": "1", "remote": "1"})
	h.clusterUID("uid-a")
	h.syncExit(0)
	writeStub(t, h.bin, "helmfile", `
for a in "$@"; do
  case "$a" in
    --version) echo "helmfile version 1.9.0"; exit 0 ;;
    build) [ -f "`+h.bin+`/build-fails" ] && { echo "build broke" >&2; exit 1; }; cat "`+h.bin+`/build.yaml"; exit 0 ;;
    sync) echo "$*" >>"`+h.syncs+`"
      if [ -f "`+h.bin+`/fail-once" ]; then rm "`+h.bin+`/fail-once"; echo "dial tcp: connection refused" >&2; exit 1; fi
      exit "$(cat "`+h.bin+`/sync-exit")" ;;
  esac
done
echo "unexpected helmfile call: $*" >&2; exit 3
`)
	writeStub(t, h.bin, "helm", `
case "$1" in
  version) echo "v3.19.0" ;;
  list) cat "`+h.bin+`/helm-list.json" ;;
  *) echo "unexpected helm call: $*" >&2; exit 3 ;;
esac
`)
	writeStub(t, h.bin, "kubectl", `cat "`+h.bin+`/uid"`)
	h.env = append(os.Environ(),
		"PATH="+h.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STAGING_RELEASE_STATE="+h.state,
		"RETRY_ATTEMPTS=1",
	)
	return h
}

func (h *syncChangedHost) write(rel, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.checkout, rel), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *syncChangedHost) git(args ...string) {
	h.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = h.checkout
	if out, err := cmd.CombinedOutput(); err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (h *syncChangedHost) stub(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.bin, name), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *syncChangedHost) build(yaml string)     { h.stub("build.yaml", yaml) }
func (h *syncChangedHost) clusterUID(uid string) { h.stub("uid", uid) }
func (h *syncChangedHost) syncExit(code int) {
	h.stub("sync-exit", map[int]string{0: "0", 1: "1"}[code])
}

func (h *syncChangedHost) revisions(revs map[string]string) {
	namespaces := map[string]string{"local": "system", "remote": "monitoring"}
	var entries []string
	for name, rev := range revs {
		entries = append(entries, `{"name":"`+name+`","namespace":"`+namespaces[name]+`","revision":"`+rev+`","status":"deployed"}`)
	}
	h.stub("helm-list.json", "["+strings.Join(entries, ",")+"]")
}

// run runs the script with the arguments the platform task passes, and returns its output and
// the sync calls it made, one line each.
func (h *syncChangedHost) run(env ...string) (string, []string, error) {
	h.t.Helper()
	_ = os.Remove(h.syncs)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "sync-changed.sh"),
		"helmfile", "--selector", "name!=promtail", "-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", "staging", "sync", "--skip-refresh")
	cmd.Dir = h.checkout
	cmd.Env = append(append([]string{}, h.env...), env...)
	out, err := cmd.CombinedOutput()
	var syncs []string
	if b, readErr := os.ReadFile(h.syncs); readErr == nil {
		syncs = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return string(out), syncs, err
}

func (h *syncChangedHost) mustRun(env ...string) []string {
	h.t.Helper()
	out, syncs, err := h.run(env...)
	if err != nil {
		h.t.Fatalf("sync-changed.sh failed: %v\n%s", err, out)
	}
	return syncs
}

func syncedNames(t *testing.T, syncs []string) []string {
	t.Helper()
	if len(syncs) != 1 {
		t.Fatalf("want one sync, got %d: %q", len(syncs), syncs)
	}
	var names []string
	for _, field := range strings.Fields(syncs[0]) {
		if strings.HasPrefix(field, "name=") {
			names = append(names, field)
		}
	}
	return names
}

func TestSyncChangedWithoutStateSyncsWhatTheArgumentsSelect(t *testing.T) {
	h := newSyncChangedHost(t)
	syncs := h.mustRun("STAGING_RELEASE_STATE=")
	if len(syncs) != 1 || !strings.Contains(syncs[0], "--selector name!=promtail") || !strings.Contains(syncs[0], "sync --skip-refresh") {
		t.Fatalf("the rebuild path must keep the full sync with its selector, got %q", syncs)
	}
}

func TestSyncChangedSyncsEveryReleaseTheFirstTimeAndNothingWhenUnchanged(t *testing.T) {
	h := newSyncChangedHost(t)
	first := syncedNames(t, h.mustRun())
	if strings.Join(first, " ") != "name=local,namespace=system name=remote,namespace=monitoring" {
		t.Fatalf("a host with no record must sync every selected release by name, got %q", first)
	}
	if second := h.mustRun(); len(second) != 0 {
		t.Fatalf("nothing changed, but it synced %q", second)
	}
}

func TestSyncChangedSyncsOnlyTheReleaseWhoseValuesChanged(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	b, _ := os.ReadFile(filepath.Join(h.bin, "build.yaml"))
	h.build(strings.Replace(string(b), "image: api-1", "image: api-2", 1))
	if got := syncedNames(t, h.mustRun()); strings.Join(got, " ") != "name=local,namespace=system" {
		t.Fatalf("only the release with a new image must sync, got %q", got)
	}
}

func TestSyncChangedSyncsAReleaseWhoseLocalChartDependencyChanged(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	h.write("charts/library/templates.tpl", "{{/* v2 */}}\n")
	if got := syncedNames(t, h.mustRun()); strings.Join(got, " ") != "name=local,namespace=system" {
		t.Fatalf("a change in a file:// dependency must sync the chart that depends on it, got %q", got)
	}
}

func TestSyncChangedSyncsAReleaseSomethingElseUpgraded(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	h.revisions(map[string]string{"local": "1", "remote": "2"})
	if got := syncedNames(t, h.mustRun()); strings.Join(got, " ") != "name=remote,namespace=monitoring" {
		t.Fatalf("a revision this host did not make must sync that release again, got %q", got)
	}
}

func TestSyncChangedSyncsEverythingOnARebuiltCluster(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	h.clusterUID("uid-b")
	if got := syncedNames(t, h.mustRun()); len(got) != 2 {
		t.Fatalf("a cluster with another UID has no record, so every release must sync, got %q", got)
	}
}

func TestSyncChangedSyncsAReleaseLastSyncedLongerAgoThanTheMaximumAge(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	if got := syncedNames(t, h.mustRun("STAGING_RELEASE_MAX_AGE=-1")); len(got) != 2 {
		t.Fatalf("records older than the maximum age must sync again, got %q", got)
	}
}

func TestSyncChangedFallsBackToTheFullSyncWhenTheBuildFails(t *testing.T) {
	h := newSyncChangedHost(t)
	h.stub("build-fails", "")
	out, syncs, err := h.run()
	if err != nil {
		t.Fatalf("sync-changed.sh failed: %v\n%s", err, out)
	}
	if len(syncs) != 1 || !strings.Contains(syncs[0], "--selector name!=promtail") {
		t.Fatalf("a build that fails must sync what the arguments select, got %q", syncs)
	}
	if !strings.Contains(out, "build broke") {
		t.Errorf("the fallback must say why, got:\n%s", out)
	}
}

func TestSyncChangedRecordsNothingWhenTheSyncFails(t *testing.T) {
	h := newSyncChangedHost(t)
	h.syncExit(1)
	if out, _, err := h.run(); err == nil {
		t.Fatalf("a failed sync must fail the script:\n%s", out)
	}
	h.syncExit(0)
	if got := syncedNames(t, h.mustRun()); len(got) != 2 {
		t.Fatalf("after a failed sync every release must sync again, got %q", got)
	}
}

func TestSyncChangedWritesNoValueIntoItsRecords(t *testing.T) {
	h := newSyncChangedHost(t)
	b, _ := os.ReadFile(filepath.Join(h.bin, "build.yaml"))
	h.build(strings.Replace(string(b), "retention: 7d", "password: hunter2-secret", 1))
	h.mustRun()
	entries, err := os.ReadDir(h.state)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no record written: %v", err)
	}
	for _, e := range entries {
		content, _ := os.ReadFile(filepath.Join(h.state, e.Name()))
		if strings.Contains(string(content), "hunter2") {
			t.Fatalf("the record %s holds a value:\n%s", e.Name(), content)
		}
	}
}

func TestSyncChangedRetriesATransientFailure(t *testing.T) {
	h := newSyncChangedHost(t)
	h.stub("fail-once", "")
	out, syncs, err := h.run("RETRY_ATTEMPTS=2", "RETRY_PAUSE_SECONDS=0")
	if err != nil {
		t.Fatalf("a sync that failed once with a transient error must pass on the retry: %v\n%s", err, out)
	}
	if len(syncs) != 2 {
		t.Fatalf("want the sync run twice, got %q", syncs)
	}
}

// A release the environment turns off (installed: false) is in the state the build asks for
// while Helm has no trace of it. Every deploy synced the 17 of them staging has across core,
// build and the cells ("Helm reports it absent"), so each of those helmfile runs synced with
// nothing to change (deploy logs of 3c809f6 and 4249fb0, 2026-12-30).
func TestSyncChangedLeavesAnUninstalledReleaseThatHelmDoesNotHave(t *testing.T) {
	h := newSyncChangedHost(t)
	b, _ := os.ReadFile(filepath.Join(h.bin, "build.yaml"))
	h.build(strings.Replace(string(b), "    version: 6.24.0\n", "    version: 6.24.0\n    installed: false\n", 1))
	h.revisions(map[string]string{"local": "1"})
	h.mustRun()
	if second := h.mustRun(); len(second) != 0 {
		t.Fatalf("an uninstalled release Helm does not have is as the build wants it, but it synced %q", second)
	}
}

func TestSyncChangedSyncsAnUninstalledReleaseThatHelmStillHas(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	b, _ := os.ReadFile(filepath.Join(h.bin, "build.yaml"))
	h.build(strings.Replace(string(b), "    version: 6.24.0\n", "    version: 6.24.0\n    installed: false\n", 1))
	if got := syncedNames(t, h.mustRun()); strings.Join(got, " ") != "name=remote,namespace=monitoring" {
		t.Fatalf("a release turned off while Helm still runs it must sync, so helmfile removes it, got %q", got)
	}
}

// The deploy right after the 06:00 rebuild records every release, and with a six hour maximum
// age the first deploy six hours later synced all of them again: 5c14bdd at 18:03 on 2026-12-30
// synced 115 releases, 90 of them only for their age. The rebuild syncs every release each day,
// so a release synced seven hours ago is left alone.
func TestSyncChangedLeavesAReleaseSyncedSevenHoursAgo(t *testing.T) {
	h := newSyncChangedHost(t)
	h.mustRun()
	entries, err := os.ReadDir(h.state)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no record written: %v", err)
	}
	sevenHoursAgo := time.Now().Add(-7 * time.Hour).Unix()
	for _, e := range entries {
		file := filepath.Join(h.state, e.Name())
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		records := map[string]map[string]any{}
		if err := json.Unmarshal(content, &records); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, record := range records {
			record["synced_at"] = sevenHoursAgo
		}
		aged, _ := json.Marshal(records)
		if err := os.WriteFile(file, aged, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.mustRun(); len(got) != 0 {
		t.Fatalf("releases synced seven hours ago were synced again: %q", got)
	}
}
