// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestVersionedProbeAppBundleAddsTheVersionToTheProbeApp(t *testing.T) {
	bundle, err := VersionedProbeAppBundle("rollback", "v2-run")
	if err != nil {
		t.Fatalf("VersionedProbeAppBundle: %v", err)
	}
	entries := bundleEntries(t, bundle)
	if got := entries[probeVersionFile]; got != "v2-run" {
		t.Errorf("%s = %q, want v2-run", probeVersionFile, got)
	}
	plain := bundleEntries(t, mustBundle(t)(ProbeAppBundle("rollback")))
	for name, body := range plain {
		if entries[name] != body {
			t.Errorf("%s differs from the probe app's own bundle", name)
		}
	}
	if len(entries) != len(plain)+1 {
		t.Errorf("the bundle has %d entries, want the probe app's %d and the version", len(entries), len(plain))
	}
}

// Each version is another source: the API reuses the image of a source it already built, so
// two versions with the same bytes would run the same image.
func TestVersionedProbeAppBundleIsAnotherSourceForEachVersion(t *testing.T) {
	first := mustBundle(t)(VersionedProbeAppBundle("rollback", "v1-run"))
	again := mustBundle(t)(VersionedProbeAppBundle("rollback", "v1-run"))
	second := mustBundle(t)(VersionedProbeAppBundle("rollback", "v2-run"))
	if string(first) != string(again) {
		t.Error("two bundles of one version differ: the API would build the same source twice")
	}
	if string(first) == string(second) {
		t.Error("two versions have the same bundle: the second deploy would reuse the first image")
	}
}

func TestVersionedProbeAppBundleRefusesAnEmptyVersion(t *testing.T) {
	if _, err := VersionedProbeAppBundle("rollback", ""); err == nil {
		t.Error("an empty version was bundled; the app would answer no version and the journey could not tell its deploys apart")
	}
}

// mustBundle returns a function that takes what a bundle call returned and fails t on its error.
func mustBundle(t *testing.T) func([]byte, error) []byte {
	return func(bundle []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatalf("bundle: %v", err)
		}
		return bundle
	}
}

// The probe app answers the version of its bundle on GET /version, and null without one. Node
// is a prerequisite of these tests, as for the edge Worker's: its absence fails.
func TestTheProbeAppAnswersTheVersionOfItsBundle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version *string
	}{
		{"with a version", ptr("v1-run")},
		{"without one", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			copyProbeFixture(t, dir)
			if tc.version != nil {
				if err := os.WriteFile(filepath.Join(dir, probeVersionFile), []byte(*tc.version+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			base := startProbeApp(t, dir)
			resp, err := http.Get(base + "/version")
			if err != nil {
				t.Fatalf("GET /version: %v", err)
			}
			defer resp.Body.Close()
			var answer struct {
				Version *string `json:"version"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
				t.Fatalf("GET /version is not JSON: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /version answered %d", resp.StatusCode)
			}
			switch {
			case tc.version == nil && answer.Version != nil:
				t.Errorf("version = %q, want null", *answer.Version)
			case tc.version != nil && (answer.Version == nil || *answer.Version != *tc.version):
				t.Errorf("version = %v, want %q", answer.Version, *tc.version)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func copyProbeFixture(t *testing.T, dir string) {
	t.Helper()
	err := fs.WalkDir(probeFixture, probeFixtureRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := probeFixture.ReadFile(path)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, strings.TrimPrefix(path, probeFixtureRoot+"/"))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatalf("copy the probe app: %v", err)
	}
}

// startProbeApp runs the probe app of dir on a free port and returns its address once it
// logged that it listens.
func startProbeApp(t *testing.T, dir string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not on PATH; it is a prerequisite for the probe app's tests")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	cmd := exec.Command(node, "server.js")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the probe app: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	listening := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), `"msg":"listening"`) {
				close(listening)
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	select {
	case <-listening:
	case <-time.After(10 * time.Second):
		t.Fatal("the probe app did not listen within 10 seconds")
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// versionServer answers GET /version with the version current holds, and the status and body
// of override when it is set.
func versionServer(t *testing.T, current *atomic.Value, override *atomic.Value) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		if o, _ := override.Load().(string); o != "" {
			code, body, _ := strings.Cut(o, " ")
			var status int
			fmt.Sscan(code, &status)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"version": current.Load().(string)})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestRouteWatchKeepsEveryAnswerInOrder(t *testing.T) {
	var current, override atomic.Value
	current.Store("v1")
	override.Store("")
	server := versionServer(t, &current, &override)
	watch := WatchRoute(context.Background(), server.Client(), server.URL, 5*time.Millisecond, time.Second)
	waitForSamples(t, watch, 3)
	current.Store("v2")
	waitForVersion(t, watch, "v2")
	override.Store("502 bad gateway")
	waitForStatus(t, watch, http.StatusBadGateway)
	samples := watch.Stop()

	if samples[0].Version != "v1" || samples[0].Status != http.StatusOK {
		t.Errorf("first sample = %+v, want v1 answered 200", samples[0])
	}
	sawV2, saw502 := false, false
	for i, s := range samples {
		if i > 0 && s.At.Before(samples[i-1].At) {
			t.Errorf("sample %d was sent before sample %d", i, i-1)
		}
		switch {
		case s.Version == "v2":
			if saw502 {
				t.Errorf("sample %d answered v2 after the route answered 502", i)
			}
			sawV2 = true
		case s.Status == http.StatusBadGateway:
			if s.Problem == "" {
				t.Errorf("sample %d answered 502 with no problem named", i)
			}
			saw502 = true
		}
	}
	if !sawV2 || !saw502 {
		t.Errorf("samples saw v2 %v and 502 %v, want both", sawV2, saw502)
	}
	after := len(samples)
	time.Sleep(30 * time.Millisecond)
	if again := watch.Stop(); len(again) != after {
		t.Errorf("the watch went on after Stop: %d samples, then %d", after, len(again))
	}
}

func TestRouteWatchNamesAnAnswerThatIsNotTheProbeApps(t *testing.T) {
	var current, override atomic.Value
	current.Store("v1")
	override.Store("200 <html>maintenance</html>")
	server := versionServer(t, &current, &override)
	watch := WatchRoute(context.Background(), server.Client(), server.URL, 5*time.Millisecond, time.Second)
	waitForSamples(t, watch, 1)
	samples := watch.Stop()
	if samples[0].Version != "" || samples[0].Problem == "" {
		t.Errorf("sample = %+v, want no version and the problem named", samples[0])
	}
}

func TestRouteWatchRecordsATransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacked, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			hijacked.Close()
		}
	}))
	defer server.Close()
	watch := WatchRoute(context.Background(), server.Client(), server.URL, 5*time.Millisecond, time.Second)
	waitForSamples(t, watch, 1)
	samples := watch.Stop()
	if samples[0].Status != 0 || samples[0].Problem == "" {
		t.Errorf("sample = %+v, want no status and the error named", samples[0])
	}
}

// A request that hangs is cut at its own timeout, so one stalled answer cannot hide the
// requests that should have followed it.
func TestRouteWatchCutsARequestAtItsTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	watch := WatchRoute(context.Background(), server.Client(), server.URL, 5*time.Millisecond, 20*time.Millisecond)
	waitForSamples(t, watch, 2)
	samples := watch.Stop()
	if samples[0].Problem == "" || samples[0].Status != 0 {
		t.Errorf("sample = %+v, want the timeout named", samples[0])
	}
}

func waitForSamples(t *testing.T, w *RouteWatch, n int) {
	t.Helper()
	waitForSample(t, w, fmt.Sprintf("%d samples", n), func(s []RouteSample) bool { return len(s) >= n })
}

func waitForVersion(t *testing.T, w *RouteWatch, version string) {
	t.Helper()
	waitForSample(t, w, "a sample of "+version, func(s []RouteSample) bool { return len(s) > 0 && s[len(s)-1].Version == version })
}

func waitForStatus(t *testing.T, w *RouteWatch, status int) {
	t.Helper()
	waitForSample(t, w, fmt.Sprintf("a sample answered %d", status), func(s []RouteSample) bool { return len(s) > 0 && s[len(s)-1].Status == status })
}

func waitForSample(t *testing.T, w *RouteWatch, what string, done func([]RouteSample) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if done(w.Samples()) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the watch had no %s within 5 seconds", what)
}

// switchAt is the time the journey saw the API report the change done, in the judgement tests.
// No window follows it: from then on only the new version may answer.
var switchAt = time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)

func sample(offset time.Duration, status int, version string) RouteSample {
	s := RouteSample{At: switchAt.Add(offset), Status: status, Version: version}
	if version == "" {
		s.Problem = "no version"
	}
	return s
}

func TestJudgeRouteSwitchPassesAChangeServedWithoutAFailedRequest(t *testing.T) {
	samples := []RouteSample{
		sample(-20*time.Second, 200, "v1"), sample(-5*time.Second, 200, "v2"), sample(-4*time.Second, 200, "v1"),
		sample(time.Millisecond, 200, "v2"), sample(20*time.Second, 200, "v2"),
	}
	if err := JudgeRouteSwitch(samples, "v1", "v2", switchAt); err != nil {
		t.Errorf("JudgeRouteSwitch: %v", err)
	}
}

func TestJudgeRouteSwitchFailsWhatAVisitorWouldHaveSeenFail(t *testing.T) {
	before := sample(-20*time.Second, 200, "v1")
	after := sample(20*time.Second, 200, "v2")
	for _, tc := range []struct {
		name string
		bad  RouteSample
		want string
	}{
		{"a 5xx", sample(-time.Second, 503, ""), "503"},
		{"a 502 with a version", RouteSample{At: switchAt, Status: 502, Version: "v2"}, "502"},
		{"a 404", sample(-time.Second, 404, ""), "404"},
		{"a transport error", RouteSample{At: switchAt, Problem: "connection reset by peer"}, "connection reset by peer"},
		{"another version", sample(-time.Second, 200, "v0-earlier-run"), "v0-earlier-run"},
		{"the old version right after the switch", sample(time.Millisecond, 200, "v1"), "v1"},
		{"the old version a while after the switch", sample(11*time.Second, 200, "v1"), "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := JudgeRouteSwitch([]RouteSample{before, tc.bad, after}, "v1", "v2", switchAt)
			if err == nil {
				t.Fatal("the change was judged served")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the judgement does not name %q: %v", tc.want, err)
			}
		})
	}
}

func TestJudgeRouteSwitchNeedsTheWatchToCoverTheChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples []RouteSample
	}{
		{"no sample", nil},
		{"started after the old version was gone", []RouteSample{sample(-time.Second, 200, "v2"), sample(20*time.Second, 200, "v2")}},
		{"stopped before a request after the switch", []RouteSample{sample(-time.Second, 200, "v1"), sample(0, 200, "v2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := JudgeRouteSwitch(tc.samples, "v1", "v2", switchAt); err == nil {
				t.Error("the change was judged served")
			}
		})
	}
}

func TestJudgeRouteSwitchCountsEveryFailure(t *testing.T) {
	samples := []RouteSample{sample(-20*time.Second, 200, "v1")}
	for i := range 7 {
		samples = append(samples, sample(time.Duration(i)*time.Second, 503, ""))
	}
	samples = append(samples, sample(20*time.Second, 200, "v2"))
	err := JudgeRouteSwitch(samples, "v1", "v2", switchAt)
	if err == nil || !strings.Contains(err.Error(), "7 of 9") {
		t.Errorf("the judgement does not count the 7 failed requests of 9: %v", err)
	}
}

// With one version on both sides the route must serve that version and nothing else, from the
// first request on: a deploy that must not activate never reaches a visitor.
func TestJudgeRouteSwitchHoldsARouteToOneVersion(t *testing.T) {
	steady := []RouteSample{sample(-20*time.Second, 200, "v2"), sample(0, 200, "v2"), sample(20*time.Second, 200, "v2")}
	if err := JudgeRouteSwitch(steady, "v2", "v2", switchAt); err != nil {
		t.Errorf("a route that kept serving v2 failed: %v", err)
	}
	leaked := []RouteSample{sample(-20*time.Second, 200, "v2"), sample(0, 200, "bad"), sample(20*time.Second, 200, "v2")}
	if err := JudgeRouteSwitch(leaked, "v2", "v2", switchAt); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Errorf("a route that served the version that must not activate was judged served: %v", err)
	}
}

const releaseJSON = `{"apiVersion":"runtime.getloopscale.com/v1","kind":"EnvironmentRelease","metadata":{"name":"release"},
"spec":{"identity":{"tenantID":"t","projectID":"p","environmentUID":"u"},"epoch":1,"revision":3,"snapshot":"e30="},
"status":{"observedRevision":%d,"phase":"Promoting","conditions":[{"type":"Reconciling","status":"False"},{"type":"Ready","status":"%s"}]}}`

func TestParseCellReleaseReadsTheRevisionAndItsReadiness(t *testing.T) {
	got, err := ParseCellRelease(fmt.Sprintf(releaseJSON, 3, "True"))
	if err != nil {
		t.Fatalf("ParseCellRelease: %v", err)
	}
	want := CellRelease{Revision: 3, ObservedRevision: 3, Phase: "Promoting", Ready: true}
	if got != want {
		t.Errorf("release = %+v, want %+v", got, want)
	}
	if !got.Settled() {
		t.Error("a Ready release at its own revision is not settled")
	}
}

func TestACellReleaseIsSettledOnlyReadyAtItsOwnRevision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observed int
		ready    string
	}{
		{"an earlier revision observed", 2, "True"},
		{"not Ready", 3, "False"},
		{"readiness unknown", 3, "Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCellRelease(fmt.Sprintf(releaseJSON, tc.observed, tc.ready))
			if err != nil {
				t.Fatalf("ParseCellRelease: %v", err)
			}
			if got.Settled() {
				t.Errorf("release %+v is settled", got)
			}
		})
	}
}

func TestParseCellReleaseRefusesWhatIsNoRelease(t *testing.T) {
	for _, raw := range []string{"", "not json", `{"kind":"EnvironmentRelease","spec":{}}`} {
		if _, err := ParseCellRelease(raw); err == nil {
			t.Errorf("ParseCellRelease(%q) read a release", raw)
		}
	}
}

func TestReadCellReleaseAsksTheCellForTheEnvironmentsRelease(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 -n loop-runtime-t-p-production get environmentreleases.runtime.getloopscale.com release -o json": fmt.Sprintf(releaseJSON, 3, "True"),
	})
	got, err := ReadCellRelease(context.Background(), kubectl, "cell-1", "loop-runtime-t-p-production")
	if err != nil {
		t.Fatalf("ReadCellRelease: %v", err)
	}
	if got.Revision != 3 || !got.Ready {
		t.Errorf("release = %+v", got)
	}
	if _, err := ReadCellRelease(context.Background(), kubectl, "cell-0", "loop-runtime-t-p-production"); err == nil {
		t.Error("a cell without the release answered one")
	}
}

func releasePod(ready string, deleting bool) string {
	deletion := ""
	if deleting {
		deletion = `,"deletionTimestamp":"2027-01-04T12:00:00Z"`
	}
	return fmt.Sprintf(`{"metadata":{"name":"p"%s},"status":{"conditions":[{"type":"PodScheduled","status":"True"},{"type":"Ready","status":"%s"}]}}`, deletion, ready)
}

func TestCountReadyPodsCountsOnlyReadyPodsThatStay(t *testing.T) {
	raw := `{"items":[` + strings.Join([]string{releasePod("True", false), releasePod("True", false), releasePod("False", false), releasePod("True", true)}, ",") + `]}`
	got, err := CountReadyPods(raw)
	if err != nil {
		t.Fatalf("CountReadyPods: %v", err)
	}
	if got != 2 {
		t.Errorf("ready pods = %d, want 2 (one not Ready, one being deleted)", got)
	}
	if _, err := CountReadyPods("not json"); err == nil {
		t.Error("a list that is not JSON was counted")
	}
}

func TestReadyAppPodsSelectsTheAppsPodsByItsLabel(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 -n ns get pods -l " + appNameLabel + "=app -o json": `{"items":[` + releasePod("True", false) + `]}`,
	})
	got, err := ReadyAppPods(context.Background(), kubectl, "cell-1", "ns", "app")
	if err != nil {
		t.Fatalf("ReadyAppPods: %v", err)
	}
	if got != 1 {
		t.Errorf("ready pods = %d, want 1", got)
	}
}

func TestParseDeployOutcomeReadsTheTypedCodeOfAFailedDeploy(t *testing.T) {
	got, err := ParseDeployOutcome(`{"build_id":"b","status":"SUCCEEDED","deploy_status":"failed","deploy_error":"the release passed its progress deadline","deploy_error_code":"PROGRESS_DEADLINE_EXCEEDED"}`)
	if err != nil {
		t.Fatalf("ParseDeployOutcome: %v", err)
	}
	want := DeployOutcome{Status: "failed", Error: "the release passed its progress deadline", Code: "PROGRESS_DEADLINE_EXCEEDED"}
	if got != want {
		t.Errorf("outcome = %+v, want %+v", got, want)
	}
	if err := got.FailedWith(badDeployCode); err != nil {
		t.Errorf("a deploy failed with %s was refused: %v", badDeployCode, err)
	}
}

func TestADeployFailureWithoutItsExpectedCodeIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome DeployOutcome
	}{
		{"no code", DeployOutcome{Status: "failed", Error: "it failed"}},
		{"another typed code", DeployOutcome{Status: "failed", Code: "HEALTH_PROBE_FAILED"}},
		{"a code that is free text", DeployOutcome{Status: "failed", Code: "the probe failed"}},
		{"a deploy that did not fail", DeployOutcome{Status: "succeeded", Code: badDeployCode}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.outcome.FailedWith(badDeployCode); err == nil {
				t.Errorf("%+v was accepted as a deploy failed with %s", tc.outcome, badDeployCode)
			}
		})
	}
}

func TestParseDeployOutcomeRefusesWhatIsNotJSON(t *testing.T) {
	if _, err := ParseDeployOutcome("<html>"); err == nil {
		t.Error("an answer that is not JSON was read")
	}
}
