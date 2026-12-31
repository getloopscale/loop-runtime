// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Hermetic tests of what the app lifecycle journey is built from. The journey
// itself (journey_app_lifecycle_live_test.go) runs against staging only.

func bundleEntries(t *testing.T, bundle []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("the bundle is not gzip: %v", err)
	}
	entries := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatalf("read the bundle: %v", err)
		}
		body, _ := io.ReadAll(tr)
		entries[header.Name] = string(body)
	}
}

func TestProbeAppBundle_CarriesTheAppAndItsManifest(t *testing.T) {
	bundle, err := ProbeAppBundle(ProbeProject)
	if err != nil {
		t.Fatalf("ProbeAppBundle: %v", err)
	}

	entries := bundleEntries(t, bundle)

	for _, name := range []string{"package.json", "package-lock.json", "server.js", ".loopzero/services.json"} {
		if entries[name] == "" {
			t.Errorf("the bundle has no %s; it has %v", name, keysOf(entries))
		}
	}
}

// The source id of an upload is the hash of its content, and a deploy of a
// source that already has an image reuses the image. A bundle that changed
// between two runs would rebuild the app on every validation.
func TestProbeAppBundle_IsTheSameBytesEveryTime(t *testing.T) {
	first, err := ProbeAppBundle(ProbeProject)
	if err != nil {
		t.Fatalf("ProbeAppBundle: %v", err)
	}
	time.Sleep(1100 * time.Millisecond) // a second later, so a timestamp would show
	second, err := ProbeAppBundle(ProbeProject)
	if err != nil {
		t.Fatalf("ProbeAppBundle: %v", err)
	}

	if !bytes.Equal(first, second) {
		t.Error("two bundles of the same fixture differ")
	}
}

// The manifest is what the API validates on upload. The canonical build has
// no Dockerfile to fall back on: without `start` and a lockfile it fails.
func TestProbeAppManifest_NamesTheProjectAndAServiceTheCanonicalBuildAccepts(t *testing.T) {
	manifest, err := ProbeAppManifest(ProbeProject)
	if err != nil {
		t.Fatalf("ProbeAppManifest: %v", err)
	}
	var parsed struct {
		Version  int              `json:"version"`
		Project  string           `json:"project"`
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal(manifest, &parsed); err != nil {
		t.Fatalf("services.json is not JSON: %v", err)
	}

	if parsed.Version != 2 || parsed.Project != ProbeProject {
		t.Errorf("version=%d project=%q, want version 2 and project %q", parsed.Version, parsed.Project, ProbeProject)
	}
	if len(parsed.Services) != 1 || parsed.Services[0]["name"] != ProbeApp {
		t.Fatalf("services = %v, want the one service %q", parsed.Services, ProbeApp)
	}
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "api", "internal", "source", "services.schema.json"))
	if err != nil {
		t.Fatalf("read the API's services.json schema: %v", err)
	}
	var doc struct {
		Definitions struct {
			Service struct {
				Required []string `json:"required"`
			} `json:"Service"`
		} `json:"definitions"`
	}
	if err := json.Unmarshal(schema, &doc); err != nil || len(doc.Definitions.Service.Required) == 0 {
		t.Fatalf("the schema names no required service field: %v", err)
	}
	for _, field := range doc.Definitions.Service.Required {
		if _, ok := parsed.Services[0][field]; !ok {
			t.Errorf("the service has no %q, which the API's schema requires", field)
		}
	}
	if parsed.Services[0]["runtime"] != "node" {
		t.Errorf("runtime = %v, want node", parsed.Services[0]["runtime"])
	}
}

// The API files a source under the project its manifest names, so a journey
// that deploys to another project sends that name, in the upload's manifest
// and in the copy inside the bundle.
func TestProbeAppManifest_NamesTheProjectItIsDeployedTo(t *testing.T) {
	manifest, err := ProbeAppManifest("leftover")
	if err != nil {
		t.Fatalf("ProbeAppManifest: %v", err)
	}
	bundle, err := ProbeAppBundle("leftover")
	if err != nil {
		t.Fatalf("ProbeAppBundle: %v", err)
	}

	for where, raw := range map[string]string{"the upload's manifest": string(manifest), "the bundle's manifest": bundleEntries(t, bundle)[".loopzero/services.json"]} {
		var parsed struct {
			Project  string           `json:"project"`
			Services []map[string]any `json:"services"`
		}
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("%s is not JSON: %v", where, err)
		}
		if parsed.Project != "leftover" || len(parsed.Services) != 1 {
			t.Errorf("%s names project %q with %d service(s), want leftover with 1", where, parsed.Project, len(parsed.Services))
		}
	}
}

func TestSecretDigest_IsTheSHA256TheProbeAppAnswers(t *testing.T) {
	// printf abc | sha256sum
	if got := SecretDigest("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("SecretDigest(abc) = %s", got)
	}
}

func TestNewSecretValue_IsRandomAndLongEnough(t *testing.T) {
	a, err := NewSecretValue()
	if err != nil {
		t.Fatalf("NewSecretValue: %v", err)
	}
	b, _ := NewSecretValue()
	if len(a) < 32 || a == b {
		t.Errorf("two values of %d and %d characters, equal=%v; want 32 or more and different", len(a), len(b), a == b)
	}
}

// engineStub records what the journey's client sends.
type engineStub struct {
	t        *testing.T
	uploads  []uploadSeen
	requests []string
	bodies   map[string]map[string]any
	headers  map[string]http.Header
	answers  map[string]stubAnswer
}

type uploadSeen struct {
	parts  []string
	bundle []byte
}

type stubAnswer struct {
	status int
	body   string
}

func newEngineStub(t *testing.T) (*engineStub, Env) {
	t.Helper()
	stub := &engineStub{t: t, bodies: map[string]map[string]any{}, headers: map[string]http.Header{}, answers: map[string]stubAnswer{}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	return stub, Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}
}

func (s *engineStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.RequestURI()
	s.requests = append(s.requests, key)
	s.headers[key] = r.Header.Clone()
	if r.URL.Path == "/engine/api/v1/source/upload" {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			s.t.Errorf("upload content type: %v", err)
		}
		reader := multipart.NewReader(r.Body, params["boundary"])
		var seen uploadSeen
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(part)
			seen.parts = append(seen.parts, part.FormName())
			if part.FormName() == "bundle" {
				seen.bundle = data
			}
		}
		s.uploads = append(s.uploads, seen)
	} else if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.bodies[key] = body
	}
	answer, ok := s.answers[key]
	if !ok {
		answer = stubAnswer{http.StatusNotFound, `{"code":"NOT_STUBBED","message":"no answer for ` + key + `"}`}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

func TestEngine_UploadSendsTheManifestBeforeTheBundle(t *testing.T) {
	stub, env := newEngineStub(t)
	digest := strings.Repeat("ab", 32)
	stub.answers["POST /engine/api/v1/source/upload"] = stubAnswer{200, `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":12,"apps":["app"]}`}
	engine := NewEngine(env, "token-1")

	sourceID, err := engine.UploadSource(context.Background(), []byte(`{"version":2}`), []byte("bundle-bytes"))

	if err != nil || sourceID != "ch-"+digest {
		t.Fatalf("UploadSource = %q, %v; want ch-%s", sourceID, err, digest)
	}
	if len(stub.uploads) != 1 || strings.Join(stub.uploads[0].parts, ",") != "services_json,bundle" {
		t.Fatalf("multipart parts = %+v, want services_json then bundle: the API refuses another order", stub.uploads)
	}
	if string(stub.uploads[0].bundle) != "bundle-bytes" {
		t.Errorf("the bundle part carries %q", stub.uploads[0].bundle)
	}
	if got := stub.headers["POST /engine/api/v1/source/upload"].Get("Authorization"); got != "Bearer token-1" {
		t.Errorf("the upload was not authenticated with the token")
	}
}

// A journey builds only a source the answer pins: an answer that is not
// ch-<source_digest> with a size and apps fails the upload.
func TestEngine_UploadRefusesAnAnswerThatDoesNotPinTheArchive(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	for name, answer := range map[string]string{
		"a commit_sha alone":            `{"commit_sha":"ch-abc","apps":["app"]}`,
		"a reference of another digest": `{"commit_sha":"ch-` + strings.Repeat("cd", 32) + `","source_digest":"` + digest + `","source_size":12,"apps":["app"]}`,
		"no size":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","apps":["app"]}`,
		"no apps":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":12}`,
		"an app that is null":           `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":12,"apps":[null]}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub, env := newEngineStub(t)
			stub.answers["POST /engine/api/v1/source/upload"] = stubAnswer{200, answer}

			sourceID, err := NewEngine(env, "token-1").UploadSource(context.Background(), []byte(`{"version":2}`), []byte("bundle-bytes"))

			if err == nil {
				t.Fatalf("UploadSource accepted %s as %q", answer, sourceID)
			}
		})
	}
}

func TestEngine_ARefusalNamesTheRequestAndTheAnswerButNotWhatWasSent(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["POST /engine/api/v1/secrets?project=staging-validate"] = stubAnswer{422, `{"code":"VALIDATION_FAILED","message":"name is invalid"}`}
	engine := NewEngine(env, "token-1")

	err := engine.SetSecret(context.Background(), ProbeProject, "production", ProbeApp, "PROBE_ALPHA", "s3cr3t-value-never-shown")

	if err == nil {
		t.Fatal("a 422 was reported as success")
	}
	for _, want := range []string{"POST", "/api/v1/secrets", "422", "VALIDATION_FAILED"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "s3cr3t-value-never-shown") || strings.Contains(err.Error(), "token-1") {
		t.Errorf("the error carries the secret value or the token: %v", err)
	}
}

func TestEngine_SetSecretSendsTheValueForTheAppAndEnvironment(t *testing.T) {
	stub, env := newEngineStub(t)
	key := "POST /engine/api/v1/secrets?project=staging-validate"
	stub.answers[key] = stubAnswer{200, `{"name":"PROBE_ALPHA","created":true}`}

	if err := NewEngine(env, "token-1").SetSecret(context.Background(), ProbeProject, "production", ProbeApp, "PROBE_ALPHA", "v1"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	body := stub.bodies[key]
	if body["name"] != "PROBE_ALPHA" || body["value"] != "v1" || body["environment"] != "production" || body["app"] != ProbeApp {
		t.Errorf("the request names %v/%v/%v, want PROBE_ALPHA for app %s in production", body["name"], body["environment"], body["app"], ProbeApp)
	}
}

const planRefusal = `{"type":"https://getloopscale.com/errors/projects-exceed-plan","title":"Projects Exceed Plan","status":402,"detail":"the Starter plan allows up to 1"}`

func TestEngine_EnsureProjectCreatesItsProjectOrReusesWhatItFinds(t *testing.T) {
	for name, tc := range map[string]struct {
		list        string
		create      stubAnswer
		wantProject string
		wantCreate  bool
		wantReused  bool
	}{
		"an empty tenant": {
			list: `{"projects":[]}`, create: stubAnswer{201, `{"name":"staging-validate","team":"tn-1"}`},
			wantProject: ProbeProject, wantCreate: true,
		},
		"its own project left by an earlier run": {
			list:        `{"projects":[{"name":"staging-validate","team":"tn-1"}]}`,
			wantProject: ProbeProject,
		},
		// The validation tenant is on a plan that allows one project. A
		// project someone left there holds the only slot, and the tenant
		// exists to be validated on, so the journey deploys to it.
		"another project holds the plan's only slot": {
			list: `{"projects":[{"name":"leftover","team":"tn-1"}]}`, create: stubAnswer{402, planRefusal},
			wantProject: "leftover", wantCreate: true, wantReused: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub, env := newEngineStub(t)
			stub.answers["GET /engine/api/v1/projects"] = stubAnswer{200, tc.list}
			if tc.create.status != 0 {
				stub.answers["POST /engine/api/v1/projects"] = tc.create
			}

			got, err := NewEngine(env, "token-1").EnsureProject(context.Background(), ProbeProject)

			if err != nil {
				t.Fatalf("EnsureProject: %v", err)
			}
			if got.Name != tc.wantProject || got.TenantID != "tn-1" || got.Reused != tc.wantReused {
				t.Errorf("EnsureProject = %+v, want project %s of tn-1, reused=%v", got, tc.wantProject, tc.wantReused)
			}
			created := strings.Contains(strings.Join(stub.requests, "\n"), "POST /engine/api/v1/projects")
			if created != tc.wantCreate {
				t.Errorf("tried to create = %v, want %v; requests: %v", created, tc.wantCreate, stub.requests)
			}
		})
	}
}

// With several projects in the way the journey cannot tell which one is its
// to deploy over, and any other refusal is not about the plan.
func TestEngine_EnsureProjectFailsWhenItCannotTellWhichProjectToUse(t *testing.T) {
	for name, tc := range map[string]struct {
		list   string
		create stubAnswer
		want   string
	}{
		"two other projects":               {`{"projects":[{"name":"a","team":"tn-1"},{"name":"b","team":"tn-1"}]}`, stubAnswer{402, planRefusal}, "[a b]"},
		"a refusal that is not the plan's": {`{"projects":[{"name":"a","team":"tn-1"}]}`, stubAnswer{500, `{"code":"INTERNAL_ERROR"}`}, "HTTP 500"},
	} {
		t.Run(name, func(t *testing.T) {
			stub, env := newEngineStub(t)
			stub.answers["GET /engine/api/v1/projects"] = stubAnswer{200, tc.list}
			stub.answers["POST /engine/api/v1/projects"] = tc.create

			_, err := NewEngine(env, "token-1").EnsureProject(context.Background(), ProbeProject)

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a failure naming %s", err, tc.want)
			}
		})
	}
}

func TestEngine_SubmitBuildSendsAnIdempotencyKey(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["POST /engine/api/v1/builds"] = stubAnswer{202, `{"build_id":"build-1"}`}

	id, err := NewEngine(env, "token-1").SubmitBuild(context.Background(), map[string]any{"project_id": ProbeProject})

	if err != nil || id != "build-1" {
		t.Fatalf("SubmitBuild = %q, %v", id, err)
	}
	if stub.headers["POST /engine/api/v1/builds"].Get("Idempotency-Key") == "" {
		t.Error("the build was submitted without an Idempotency-Key, which the API requires")
	}
}

func TestEngine_PromoteNamesBothEnvironmentsAndReturnsTheNewRelease(t *testing.T) {
	stub, env := newEngineStub(t)
	key := "POST /engine/api/v1/projects/staging-validate/promote"
	stub.answers[key] = stubAnswer{202, `{"promotion_id":"promo-1","new_release":"rel-2"}`}

	release, err := NewEngine(env, "token-1").Promote(context.Background(), ProbeProject, ProbeEnvironment, PromotedEnvironment)

	if err != nil || release != "rel-2" {
		t.Fatalf("Promote = %q, %v; want rel-2", release, err)
	}
	if body := stub.bodies[key]; body["from"] != ProbeEnvironment || body["to"] != PromotedEnvironment {
		t.Errorf("the request promotes from %v to %v", body["from"], body["to"])
	}
}

func TestBuildOutcome_TellsRunningFromDoneFromFailed(t *testing.T) {
	for status, want := range map[string]string{
		"SUCCEEDED": "succeeded", "FAILED": "failed", "CANCELLED": "failed", "TIMED_OUT": "failed",
		"QUEUED": "running", "BUILDING": "running", "DEPLOYING": "running", "": "running",
	} {
		if got := BuildOutcome(status); got != want {
			t.Errorf("BuildOutcome(%q) = %s, want %s", status, got, want)
		}
	}
}

func TestStreamHasLine_FindsTheMarkerInAnEventStream(t *testing.T) {
	stream := "event: log\ndata: {\"line\":\"{\\\"msg\\\":\\\"listening\\\"}\"}\n\n" +
		": keepalive\n\n" +
		"event: log\ndata: {\"line\":\"{\\\"msg\\\":\\\"request\\\",\\\"marker\\\":\\\"mk-123\\\"}\"}\n\n"

	found, err := StreamHasLine(context.Background(), strings.NewReader(stream), "mk-123")
	if err != nil || !found {
		t.Fatalf("StreamHasLine = %v, %v; want the marker found", found, err)
	}

	found, err = StreamHasLine(context.Background(), strings.NewReader(stream), "mk-999")
	if err != nil || found {
		t.Fatalf("StreamHasLine = %v, %v; want not found when the stream ends without the marker", found, err)
	}
}

func TestRolloutReplicas_ReadsSpecReplicasFromTheCellThatHasTheRollout(t *testing.T) {
	var calls []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[1] == "cell-0" {
			return "", fmt.Errorf(`Error from server (NotFound): namespaces "ns-1" not found`)
		}
		return "2", nil
	}

	replicas, cell, err := RolloutReplicas(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns-1", "staging-validate-app")

	if err != nil || replicas != 2 || cell != "cell-1" {
		t.Fatalf("RolloutReplicas = %d, %q, %v; want 2 on cell-1", replicas, cell, err)
	}
	want := "--context cell-1 -n ns-1 get rollouts.argoproj.io staging-validate-app -o jsonpath={.spec.replicas}"
	if calls[len(calls)-1] != want {
		t.Errorf("kubectl ran with %q, want %q", calls[len(calls)-1], want)
	}
}

func TestRolloutReplicas_FailsWhenNoCellHasTheRollout(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("not found") }

	if _, _, err := RolloutReplicas(context.Background(), kubectl, []string{"cell-0"}, "ns-1", "r"); err == nil {
		t.Fatal("no error although no cell has the rollout")
	}
	if _, _, err := RolloutReplicas(context.Background(), kubectl, nil, "ns-1", "r"); err == nil || !strings.Contains(err.Error(), CellContextsEnv) {
		t.Fatalf("err = %v, want it to name %s when no cell context is configured", err, CellContextsEnv)
	}
}

func TestTenantNamespace_IsTheEnvironmentsNamespaceOnTheCell(t *testing.T) {
	if got := TenantNamespace("tn-550e0845313d5feb", "loop-app", "production"); got != "loop-runtime-tn-550e0845313d5feb-loop-app-production" {
		t.Errorf("TenantNamespace = %s", got)
	}
}

func TestWaitFor_ReportsTheStepAndTheLastStateWhenTheDeadlinePasses(t *testing.T) {
	attempts := 0
	err := WaitFor(context.Background(), "step 9: the widget turns blue", 60*time.Millisecond, 10*time.Millisecond, func(context.Context) (bool, string) {
		attempts++
		return false, "still red"
	})

	if err == nil || attempts < 2 {
		t.Fatalf("err = %v after %d attempts, want a timeout after several", err, attempts)
	}
	for _, want := range []string{"step 9: the widget turns blue", "still red", "60ms"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not carry %q", err, want)
		}
	}
}

// A read still in flight when the deadline passes is cut by it, and what it reports is the cut,
// not the state it went to read. The error names what the check reads once the cut is behind it.
func TestWaitFor_NamesTheStateTheCheckReadsWhenTheDeadlineCutsTheRead(t *testing.T) {
	attempts := 0
	err := WaitFor(context.Background(), "step 9: the widget turns blue", 50*time.Millisecond, time.Millisecond, func(ctx context.Context) (bool, string) {
		attempts++
		if attempts == 1 {
			<-ctx.Done()
			return false, ctx.Err().Error()
		}
		if ctx.Err() != nil {
			return false, ctx.Err().Error()
		}
		return false, "still red"
	})

	if err == nil || !strings.Contains(err.Error(), "still red") {
		t.Fatalf("err = %v after %d attempts, want the state the check read after the cut", err, attempts)
	}
	if !strings.Contains(err.Error(), "50ms") {
		t.Errorf("the error %q does not name the wait it gave up on", err)
	}
}

func TestWaitFor_StopsAsSoonAsTheConditionHolds(t *testing.T) {
	attempts := 0
	err := WaitFor(context.Background(), "step", time.Minute, time.Millisecond, func(context.Context) (bool, string) {
		attempts++
		return attempts == 3, "not yet"
	})

	if err != nil || attempts != 3 {
		t.Fatalf("err = %v after %d attempts, want success on the third", err, attempts)
	}
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestHPAStatus_ReadsTheMetricsAndWhetherTheHPACanScale(t *testing.T) {
	var calls []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[1] == "cell-0" {
			return "", fmt.Errorf(`Error from server (NotFound): horizontalpodautoscalers "x" not found`)
		}
		return "cpu memory|True|ValidMetricFound", nil
	}

	got, err := HPAStatus(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns-1", "staging-validate-app")

	if err != nil {
		t.Fatalf("HPAStatus: %v", err)
	}
	if strings.Join(got.Metrics, ",") != "cpu,memory" || !got.ScalingActive || got.Reason != "ValidMetricFound" || got.Cell != "cell-1" {
		t.Errorf("HPAStatus = %+v, want cpu and memory, active, on cell-1", got)
	}
	if !strings.Contains(calls[len(calls)-1], "get horizontalpodautoscalers.autoscaling staging-validate-app") {
		t.Errorf("kubectl ran with %q", calls[len(calls)-1])
	}
}

func TestHPAStatus_ReportsAnHPAThatReadsNoMetric(t *testing.T) {
	// What the cells answered before they had a metrics server.
	kubectl := func(context.Context, ...string) (string, error) {
		return "cpu|False|FailedGetResourceMetric", nil
	}

	got, err := HPAStatus(context.Background(), kubectl, []string{"cell-0"}, "ns-1", "app")

	if err != nil || got.ScalingActive || got.Reason != "FailedGetResourceMetric" {
		t.Errorf("HPAStatus = %+v, %v; want inactive with the reason", got, err)
	}
}

func TestHPAStatus_FailsWhenNoCellHasTheHPA(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("not found") }

	if _, err := HPAStatus(context.Background(), kubectl, []string{"cell-0"}, "ns-1", "app"); err == nil {
		t.Fatal("no error although no cell has the HPA")
	}
}

// The API reads the environment of a status from env, and answers production
// for any other parameter (#639).
func TestEngine_StatusReadsTheEnvironmentItIsAskedFor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env := r.URL.Query().Get("env")
		if env == "" {
			env = "production"
		}
		_, _ = fmt.Fprintf(w, `{"url":"https://%s.example","sync_status":"synced","active_release":{"id":"rel-%s"}}`, env, env)
	}))
	defer srv.Close()

	status, err := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1").Status(context.Background(), ProbeProject, "promoted")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.ActiveRelease == nil || status.ActiveRelease.ID != "rel-promoted" {
		t.Errorf("the status of promoted answered %+v, the status of another environment", status.ActiveRelease)
	}
}

func TestEngine_DeleteProjectAndTenantCountWhatIsAlreadyGoneAsDeleted(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["DELETE /engine/api/v1/projects/cap001"] = stubAnswer{202, `{}`}
	stub.answers["DELETE /engine/api/v1/tenants/t-1"] = stubAnswer{202, `{}`}
	engine := NewEngine(env, "token-1")

	if err := engine.DeleteProject(context.Background(), "cap001"); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if err := engine.DeleteTenant(context.Background(), "t-1"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	// Not stubbed: the stub answers 404, a project or team that is already gone.
	if err := engine.DeleteProject(context.Background(), "cap002"); err != nil {
		t.Errorf("a project that is already gone counts as deleted: %v", err)
	}
	for _, key := range []string{"DELETE /engine/api/v1/projects/cap001", "DELETE /engine/api/v1/tenants/t-1"} {
		if stub.headers[key].Get("Idempotency-Key") == "" {
			t.Errorf("%s was sent without an Idempotency-Key", key)
		}
	}
}

func TestEngine_DeleteProjectReportsARefusal(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["DELETE /engine/api/v1/projects/cap001"] = stubAnswer{500, `{"code":"INTERNAL"}`}

	err := NewEngine(env, "token-1").DeleteProject(context.Background(), "cap001")

	var refusal *EngineRefusal
	if !errors.As(err, &refusal) || refusal.Status != 500 {
		t.Fatalf("DeleteProject = %v, want the refusal with HTTP 500", err)
	}
}

// CreateProject never falls back to another project: a refusal by the plan is the caller's to see.
func TestEngine_CreateProjectReturnsItsTeamOrTheRefusal(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["POST /engine/api/v1/projects"] = stubAnswer{201, `{"name":"cap001","team":"t-1"}`}
	team, err := NewEngine(env, "token-1").CreateProject(context.Background(), "cap001")
	if err != nil || team != "t-1" || stub.bodies["POST /engine/api/v1/projects"]["name"] != "cap001" {
		t.Fatalf("CreateProject = %q, %v; body %v", team, err, stub.bodies["POST /engine/api/v1/projects"])
	}

	stub.answers["POST /engine/api/v1/projects"] = stubAnswer{402, `{"code":"projects-exceed-plan"}`}
	_, err = NewEngine(env, "token-1").CreateProject(context.Background(), "cap011")
	var refusal *EngineRefusal
	if !errors.As(err, &refusal) || refusal.Status != 402 {
		t.Errorf("CreateProject over the plan = %v, want the 402", err)
	}
}

// The dials of a step run side by side: four dials the network drops cost one connect
// timeout, not four, and each answer stays with its target.
func TestProbeDialsAsksForEveryTargetAtOnce(t *testing.T) {
	const wait = 300 * time.Millisecond
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(wait)
		ms := len(r.URL.Query().Get("host"))
		fmt.Fprintf(w, `{"connected":false,"error":"ETIMEDOUT","ms":%d}`, ms)
	}))
	defer app.Close()
	targets := []DialTarget{{Host: "a", Port: 1}, {Host: "bb", Port: 2}, {Host: "ccc", Port: 3}, {Host: "dddd", Port: 4}}

	started := time.Now()
	answers, err := ProbeDials(context.Background(), app.Client(), app.URL, targets)
	took := time.Since(started)

	if err != nil {
		t.Fatal(err)
	}
	if took >= 2*wait {
		t.Errorf("four dials took %s, about one dial each after the other (%s each)", took, wait)
	}
	for i, answer := range answers {
		if answer.MS != len(targets[i].Host) {
			t.Errorf("answer %d is %+v, the answer of another target", i, answer)
		}
	}
}

// A dial the app cannot answer fails the call, naming the target.
func TestProbeDialsFailsWhenADialFails(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("host") == "bad" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"connected":true,"ms":1}`)
	}))
	defer app.Close()
	_, err := ProbeDials(context.Background(), app.Client(), app.URL, []DialTarget{{Host: "good", Port: 1}, {Host: "bad", Port: 2}})
	if err == nil || !strings.Contains(err.Error(), "bad:2") {
		t.Fatalf("a failed dial gave %v, want an error that names bad:2", err)
	}
}

// The steps of a pro canary as the API renders them at 10% of the plans' pauses.
const proCanaryAtTenPercent = `[{"setWeight":20},{"pause":{"duration":"3s"}},{"pause":{"duration":"6s"}},{"setWeight":50},{"pause":{"duration":"3s"}}]`

func completedAt(base time.Time, seconds ...int) map[int]time.Time {
	at := map[int]time.Time{}
	for i, s := range seconds {
		at[i+1] = base.Add(time.Duration(s) * time.Second)
	}
	return at
}

func TestParseCanaryStepsReadsWeightsPausesAndAnalysis(t *testing.T) {
	steps, err := ParseCanarySteps([]byte(`[{"setWeight":20},{"pause":{"duration":"30s"}},{"analysis":{"templates":[{"templateName":"a"}]}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 || steps[0].Weight == nil || *steps[0].Weight != 20 || !steps[1].IsPause || steps[1].Pause != 30*time.Second || !steps[2].Analysis {
		t.Fatalf("parsed %+v", steps)
	}
}

// rolloutStatus is the JSON of a Rollout at one read: its pod template hash and its step.
func rolloutStatus(hash string, step int) string {
	return fmt.Sprintf(`{"status":{"currentPodHash":%q,"currentStepIndex":%d,"phase":"Progressing"}}`, hash, step)
}

// A step completes when the Rollout is first read past it, on the revision the canary
// rolls out: reads of the revision it ran before, and of steps it was already past, set
// nothing.
func TestCanaryCompletionsReadTheRolloutsStepOfTheNewRevision(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	at := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	samples := []RolloutSample{
		{At: at(-5), PodHash: "old", StepIndex: 5},
		{At: at(-1), PodHash: "old", StepIndex: 5},
		{At: at(0), PodHash: "new", StepIndex: 0},
		{At: at(0.5), PodHash: "new", StepIndex: 1},
		{At: at(1), PodHash: "new", StepIndex: 1},
		{At: at(3.5), PodHash: "new", StepIndex: 2},
		{At: at(9.5), PodHash: "new", StepIndex: 4},
		{At: at(13), PodHash: "new", StepIndex: 5},
	}
	got, err := CanaryCompletions(samples, "old", 5)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]time.Time{1: at(0.5), 2: at(3.5), 3: at(9.5), 4: at(9.5), 5: at(13)}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for step, w := range want {
		if !got[step].Equal(w) {
			t.Errorf("step %d completed at %s, want %s", step, got[step], w)
		}
	}
	if _, err := CanaryCompletions(samples[:7], "old", 5); err == nil || !strings.Contains(err.Error(), "4 of 5") {
		t.Errorf("a canary read at step 4 of 5 gave %v, want an error that says 4 of 5", err)
	}
	if _, err := CanaryCompletions(samples[:2], "old", 5); err == nil {
		t.Error("the revision the Rollout ran before passed as the canary")
	}
}

// streamOf is a kubectl --watch that writes the reads of one watch each time it starts, and
// fails the test if it is asked for anything but a watch of Rollout app.
func streamOf(t *testing.T, watches ...[]string) (KubectlStream, *int) {
	started := 0
	return func(_ context.Context, args ...string) (io.ReadCloser, func() error, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "events") {
			t.Errorf("the watch read events: %s", joined)
		}
		if joined != "--context cell-0 -n ns get rollouts.argoproj.io app --watch -o json" {
			t.Fatalf("unexpected kubectl %s", joined)
		}
		reads := watches[min(started, len(watches)-1)]
		started++
		return io.NopCloser(strings.NewReader(strings.Join(reads, "\n"))), func() error { return nil }, nil
	}, &started
}

// The step comes from the Rollout's own status: Kubernetes Events are best effort, and
// client-go keeps only 25 of an object's events (#1962), so a canary whose events for steps
// 4 and 5 were dropped still reaches its last step. A watch the server closes is started
// again, and the watch stops at the last step.
func TestWatchRolloutCanaryReadsTheRolloutAndNotItsEvents(t *testing.T) {
	stream, started := streamOf(t,
		[]string{rolloutStatus("old", 5), rolloutStatus("new", 0), rolloutStatus("new", 1)},
		[]string{rolloutStatus("new", 3), rolloutStatus("new", 5), rolloutStatus("new", 5)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := WatchRolloutCanary(ctx, stream, "cell-0", "ns", "app", 5).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("completions %v, want steps 1 to 5", got)
	}
	if *started != 2 {
		t.Errorf("the watch started %d times, want twice: once, and again after the server closed it", *started)
	}
}

// A canary that never reaches its last step fails with where it stopped.
func TestWatchRolloutCanaryNamesTheStepItStoppedAt(t *testing.T) {
	stream, _ := streamOf(t, []string{rolloutStatus("old", 5), rolloutStatus("new", 2)})
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err := WatchRolloutCanary(ctx, stream, "cell-0", "ns", "app", 5).Wait()
	if err == nil || !strings.Contains(err.Error(), "2 of 5") {
		t.Fatalf("a canary held at step 2 gave %v, want an error that says 2 of 5", err)
	}
}

// A canary that took the pauses it declares, at the share the platform renders, passes.
func TestCheckCanaryPausesAcceptsPausesTakenAsDeclared(t *testing.T) {
	steps, _ := ParseCanarySteps([]byte(proCanaryAtTenPercent))
	base := time.Now()
	if err := CheckCanaryPauses(steps, completedAt(base, 0, 3, 10, 14, 18), 10); err != nil {
		t.Fatal(err)
	}
	full, _ := ParseCanarySteps([]byte(`[{"setWeight":20},{"pause":{"duration":"30s"}},{"pause":{"duration":"60s"}},{"setWeight":50},{"pause":{"duration":"30s"}}]`))
	if err := CheckCanaryPauses(full, completedAt(base, 0, 31, 92, 99, 130), 100); err != nil {
		t.Fatal(err)
	}
}

// The full pauses rendered where the platform should shorten them, or the other way round,
// fail: the configuration did not reach the Rollout.
func TestCheckCanaryPausesRefusesPausesOfAnotherPercentage(t *testing.T) {
	full, _ := ParseCanarySteps([]byte(`[{"setWeight":20},{"pause":{"duration":"30s"}},{"pause":{"duration":"60s"}},{"setWeight":50},{"pause":{"duration":"30s"}}]`))
	err := CheckCanaryPauses(full, completedAt(time.Now(), 0, 30, 90, 95, 125), 10)
	if err == nil || !strings.Contains(err.Error(), "not a plan pause at 10%") {
		t.Fatalf("full pauses checked at 10%%: %v", err)
	}
	short, _ := ParseCanarySteps([]byte(proCanaryAtTenPercent))
	if err := CheckCanaryPauses(short, completedAt(time.Now(), 0, 3, 9, 13, 16), 100); err == nil {
		t.Fatal("pauses of 10% checked at 100% passed")
	}
}

// A pause the controller cut short or held much longer than declared fails, and so does a
// canary with a step that never completed.
func TestCheckCanaryPausesRefusesAPauseNotTakenAsDeclared(t *testing.T) {
	steps, _ := ParseCanarySteps([]byte(proCanaryAtTenPercent))
	for name, at := range map[string]map[int]time.Time{
		"cut short":      completedAt(time.Now(), 0, 0, 6, 10, 13),
		"held 30s":       completedAt(time.Now(), 0, 30, 36, 40, 43),
		"step 5 missing": completedAt(time.Now(), 0, 3, 9, 13),
	} {
		if err := CheckCanaryPauses(steps, at, 10); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if err := CheckCanaryPauses([]CanaryStep{{Weight: new(int)}}, completedAt(time.Now(), 0), 10); err == nil {
		t.Error("a canary without a pause passed")
	}
}

// Two Traefik pods refuse one client only past 200 a second after a burst of 400; the probe
// aims at twice their average.
func TestRateLimitProbeRateCoversEveryTraefikPod(t *testing.T) {
	if got := RateLimitProbeRate(2); got != 400 {
		t.Errorf("RateLimitProbeRate(2) = %v, want 400", got)
	}
	if got := RateLimitProbeRate(1); got != 200 {
		t.Errorf("RateLimitProbeRate(1) = %v, want 200", got)
	}
}

// A round under the needed rate doubles the workers up to the cap; a round that reached it
// keeps them. The cap is 256: on 915a7b197 rounds of 512 and 1024 workers through the
// aws-emulator's load balancer slowed every other journey and answered 502 (#1948). The step
// proves the limiter; it does not load test the host.
func TestNextBurstWorkersDoublesUntilTheRateIsReached(t *testing.T) {
	for _, tc := range []struct {
		workers      int
		rate, needed float64
		want         int
	}{
		{128, 174, 400, 256},
		{256, 300, 400, 256},
		{256, 450, 400, 256},
		{128, 450, 400, 128},
	} {
		if got := NextBurstWorkers(tc.workers, tc.rate, tc.needed); got != tc.want {
			t.Errorf("NextBurstWorkers(%d, %v, %v) = %d, want %d", tc.workers, tc.rate, tc.needed, got, tc.want)
		}
	}
	if RateLimitProbeMaxWorkers > 256 {
		t.Errorf("RateLimitProbeMaxWorkers = %d: step 1c sends at most 256 requests at once", RateLimitProbeMaxWorkers)
	}
}

// The stream pages forward from its start, 500 lines a poll, so a window that opens before a
// flood of the app's own lines spends the whole stream on them. On 2026-12-31 step 1c had logged
// 5075 lines in the four minutes before step 4's marker, and three 20 s streams of 5m each ended
// before reaching it (validate of b6f0221). The window starts just before the marked request.
func TestLogStreamLookback_StartsJustBeforeTheMarkedRequest(t *testing.T) {
	sent := time.Date(2026, 12, 31, 6, 57, 54, 0, time.UTC)
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{sent, "30s"},
		{sent.Add(1500 * time.Millisecond), "32s"},
		{sent.Add(80 * time.Second), "110s"},
	} {
		if got := LogStreamLookback(sent, c.now); got != c.want {
			t.Errorf("LogStreamLookback(sent, sent+%s) = %q, want %q", c.now.Sub(sent), got, c.want)
		}
	}
}

// An answer the edge gave in the app's place, such as Traefik's 503 "no available server" in the
// instant after a release went active, is not the app's answer: only one whose body carries the
// probe app's mark is (fixtures/env-probe/server.js). The mark is in the body because the
// staging edge's CloudFront drops the origin's own response headers, so a header never reached
// the journey and every answer of the app read as the edge's (#2022). A JSON answer without
// the mark, such as an edge's own {"error":"not found"}, is still the edge's.
func TestAppAnswerTellsTheAppFromTheEdge(t *testing.T) {
	answerWith := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch answerWith {
		case "edge":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "no available server\n")
		case "edge-json":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not found"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not found","env_probe":"answered"}`)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		answerWith string
		status     int
		fromApp    bool
		reads      string
	}{
		{"edge", http.StatusServiceUnavailable, false, "HTTP 503 from the edge: no available server"},
		{"edge-json", http.StatusNotFound, false, `HTTP 404 from the edge: {"error":"not found"}`},
		{"app", http.StatusNotFound, true, `HTTP 404 from the app: {"error":"not found","env_probe":"answered"}`},
	} {
		answerWith = tc.answerWith
		answer, err := AppAnswer(context.Background(), server.Client(), server.URL, "/health")
		if err != nil {
			t.Fatal(err)
		}
		if answer.Status != tc.status || answer.FromApp != tc.fromApp {
			t.Errorf("%s: answer = %+v, want status %d, from the app %v", tc.answerWith, answer, tc.status, tc.fromApp)
		}
		if got := answer.String(); got != tc.reads {
			t.Errorf("%s: the answer reads %q, want %q", tc.answerWith, got, tc.reads)
		}
	}
}

// An edge answer a journey waits through is logged on a line of its own, so the rate of
// 503s after a release went active is measured instead of hidden (#2022).
func TestEdgeAnswerLineNamesTheStatusAndTheTime(t *testing.T) {
	at := time.Date(2026, 12, 31, 12, 39, 28, 771000000, time.UTC)
	got := EdgeAnswerLine(at, "/health", AppReply{Status: http.StatusServiceUnavailable, Body: "no available server\n"})
	want := "EDGE-503-AFTER-ACTIVE at 2026-12-31T12:39:28.771Z GET /health: HTTP 503 from the edge: no available server"
	if got != want {
		t.Errorf("EdgeAnswerLine = %q, want %q", got, want)
	}
	if got := EdgeAnswerLine(at, "/health", AppReply{Status: http.StatusBadGateway}); !strings.HasPrefix(got, "EDGE-502-AFTER-ACTIVE at ") {
		t.Errorf("a 502 reads %q", got)
	}
}
