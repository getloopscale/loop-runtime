// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	scaleCell      = "cell-1"
	scaleNamespace = "env-7f3a"
	scaleName      = "shop-app"
	scaleUID       = "uid-deployment"
)

var scaleWorkload = Workload{Cell: scaleCell, Namespace: scaleNamespace, Name: scaleName, UID: scaleUID}

func scaleJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func scaleDeploymentItem(namespace, name, uid string) map[string]any {
	return map[string]any{"metadata": map[string]any{"namespace": namespace, "name": name, "uid": uid}}
}

const tenantDeploymentsCommand = "--context cell-1 get deployments.apps -A -l runtime.getloopscale.com/tenant=t1,runtime.getloopscale.com/app-name=app -o json"

// The journey finds the app by the labels the renderer puts on it, in whatever namespace the
// delivery path chose, and keeps the namespace and UID the cell reports.
func TestTenantDeploymentFindsTheAppInTheNamespaceTheCellReports(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		tenantDeploymentsCommand: scaleJSON(t, map[string]any{"items": []any{scaleDeploymentItem(scaleNamespace, scaleName, scaleUID)}}),
	})

	got, err := TenantDeployment(context.Background(), kubectl, scaleCell, "t1", "app")
	if err != nil {
		t.Fatal(err)
	}
	if got != scaleWorkload {
		t.Fatalf("got %+v, want %+v", got, scaleWorkload)
	}
}

// No Deployment and two Deployments are both errors: the journey's tenant deploys one app once,
// and picking one of two would assert on the wrong workload.
func TestTenantDeploymentRefusesNoneAndMoreThanOne(t *testing.T) {
	for name, items := range map[string][]any{
		"none": {},
		"two":  {scaleDeploymentItem("ns-a", "shop-app", "u1"), scaleDeploymentItem("ns-b", "shop-app", "u2")},
	} {
		t.Run(name, func(t *testing.T) {
			kubectl := answeringKubectl(map[string]string{tenantDeploymentsCommand: scaleJSON(t, map[string]any{"items": items})})
			_, err := TenantDeployment(context.Background(), kubectl, scaleCell, "t1", "app")
			if err == nil {
				t.Fatal("got no error")
			}
			if name == "two" && (!strings.Contains(err.Error(), "ns-a/shop-app") || !strings.Contains(err.Error(), "ns-b/shop-app")) {
				t.Fatalf("the error does not name both Deployments: %v", err)
			}
		})
	}
}

const (
	scaleDeploymentCommand = "--context cell-1 -n env-7f3a get deployments.apps shop-app -o json"
	scalePodsCommand       = "--context cell-1 -n env-7f3a get pods -l app=shop-app,runtime.getloopscale.com/tenant=t1 -o json"
)

func scaleDeploymentJSON(t *testing.T, replicas int, ready *int) string {
	t.Helper()
	status := map[string]any{}
	if ready != nil {
		status["readyReplicas"] = *ready
	}
	return scaleJSON(t, map[string]any{
		"metadata": map[string]any{"uid": scaleUID},
		"spec": map[string]any{
			"replicas": replicas,
			// Two labels, given out of order: the pod selector must not depend on map order.
			"selector": map[string]any{"matchLabels": map[string]any{"runtime.getloopscale.com/tenant": "t1", "app": scaleName}},
		},
		"status": status,
	})
}

func scalePodItem(name string, terminating bool) map[string]any {
	meta := map[string]any{"name": name}
	if terminating {
		meta["deletionTimestamp"] = "2026-12-25T20:00:00Z"
	}
	return map[string]any{"metadata": meta}
}

// A pause is zero pods, so a terminating pod still counts; and a Deployment at zero has no
// readyReplicas at all, which is zero, not an error.
func TestReadWorkloadScaleCountsEveryPodTheSelectorMatches(t *testing.T) {
	two := 2
	kubectl := answeringKubectl(map[string]string{
		scaleDeploymentCommand: scaleDeploymentJSON(t, 3, &two),
		scalePodsCommand:       scaleJSON(t, map[string]any{"items": []any{scalePodItem("p1", false), scalePodItem("p2", false), scalePodItem("p3", true)}}),
	})

	got, err := ReadWorkloadScale(context.Background(), kubectl, scaleWorkload)
	if err != nil {
		t.Fatal(err)
	}
	want := WorkloadScale{UID: scaleUID, Desired: 3, Ready: 2, Pods: []string{"p1", "p2", "p3"}, Terminating: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	kubectl = answeringKubectl(map[string]string{
		scaleDeploymentCommand: scaleDeploymentJSON(t, 0, nil),
		scalePodsCommand:       scaleJSON(t, map[string]any{"items": []any{}}),
	})
	got, err = ReadWorkloadScale(context.Background(), kubectl, scaleWorkload)
	if err != nil {
		t.Fatal(err)
	}
	if got.Desired != 0 || got.Ready != 0 || len(got.Pods) != 0 {
		t.Fatalf("a Deployment at zero read as %+v", got)
	}
}

const scaledObjectsCommand = "--context cell-1 -n env-7f3a get scaledobjects.keda.sh -o json"

func scaledObjectItem(name, uid, target string, annotations map[string]string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "uid": uid, "annotations": annotations},
		"spec":     map[string]any{"scaleTargetRef": map[string]any{"name": target}},
	}
}

func TestCanonicalScaledObjectIsTheOneThatTargetsTheWorkload(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{scaledObjectsCommand: scaleJSON(t, map[string]any{"items": []any{
		scaledObjectItem("other-so", "u-other", "other-app", map[string]string{PausedReplicasAnnotation: "0"}),
		scaledObjectItem("shop-app-so", "u-so", scaleName, map[string]string{PausedReplicasAnnotation: "0"}),
	}})})

	chain, found, err := CanonicalScaledObject(context.Background(), kubectl, scaleWorkload)
	if err != nil {
		t.Fatal(err)
	}
	want := ScaleChain{Name: "shop-app-so", UID: "u-so", PausedReplicas: "0", Paused: true}
	if !found || chain != want {
		t.Fatalf("got %+v found=%v, want %+v", chain, found, want)
	}
}

func TestCanonicalScaledObjectReportsNoneAndRefusesTwoChains(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{scaledObjectsCommand: scaleJSON(t, map[string]any{"items": []any{
		scaledObjectItem("other-so", "u-other", "other-app", nil),
	}})})
	_, found, err := CanonicalScaledObject(context.Background(), kubectl, scaleWorkload)
	if err != nil || found {
		t.Fatalf("no ScaledObject targets the workload: got found=%v err=%v", found, err)
	}

	kubectl = answeringKubectl(map[string]string{scaledObjectsCommand: scaleJSON(t, map[string]any{"items": []any{
		scaledObjectItem("so-a", "u-a", scaleName, nil),
		scaledObjectItem("so-b", "u-b", scaleName, nil),
	}})})
	_, _, err = CanonicalScaledObject(context.Background(), kubectl, scaleWorkload)
	if err == nil || !strings.Contains(err.Error(), "so-a") || !strings.Contains(err.Error(), "so-b") {
		t.Fatalf("two ScaledObjects target one workload: got %v, want an error naming both", err)
	}
}

func TestServingAtNeedsExactlyThatManyReadyPodsAndNoneTerminating(t *testing.T) {
	cases := map[string]struct {
		scale WorkloadScale
		want  bool
	}{
		"serving":            {WorkloadScale{Desired: 3, Ready: 3, Pods: []string{"a", "b", "c"}}, true},
		"one not ready":      {WorkloadScale{Desired: 3, Ready: 2, Pods: []string{"a", "b", "c"}}, false},
		"asks for another":   {WorkloadScale{Desired: 2, Ready: 3, Pods: []string{"a", "b", "c"}}, false},
		"one terminating":    {WorkloadScale{Desired: 3, Ready: 3, Pods: []string{"a", "b", "c", "d"}, Terminating: 1}, false},
		"an extra pod":       {WorkloadScale{Desired: 3, Ready: 3, Pods: []string{"a", "b", "c", "d"}}, false},
		"one being replaced": {WorkloadScale{Desired: 3, Ready: 3, Pods: []string{"a", "b", "c"}, Terminating: 1}, false},
		"zero is not three":  {WorkloadScale{}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, state := ServingAt(c.scale, 3)
			if got != c.want {
				t.Fatalf("ServingAt(%+v, 3) = %v (%s), want %v", c.scale, got, state, c.want)
			}
			if state == "" {
				t.Fatal("no state described")
			}
		})
	}
}

func TestPausedAtZeroNeedsTheAnnotationAtZeroAndNoPodAtAll(t *testing.T) {
	paused := ScaleChain{Name: "so", UID: "u", PausedReplicas: "0", Paused: true}
	cases := map[string]struct {
		scale WorkloadScale
		chain ScaleChain
		found bool
		want  bool
	}{
		"paused":                  {WorkloadScale{}, paused, true, true},
		"no ScaledObject":         {WorkloadScale{}, ScaleChain{}, false, false},
		"no annotation":           {WorkloadScale{}, ScaleChain{Name: "so"}, true, false},
		"held at one":             {WorkloadScale{}, ScaleChain{Name: "so", PausedReplicas: "1", Paused: true}, true, false},
		"still asks for one":      {WorkloadScale{Desired: 1}, paused, true, false},
		"a pod still terminating": {WorkloadScale{Pods: []string{"a"}, Terminating: 1}, paused, true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, state := PausedAtZero(c.scale, c.chain, c.found)
			if got != c.want || state == "" {
				t.Fatalf("PausedAtZero = %v (%q), want %v", got, state, c.want)
			}
		})
	}
}

func TestResumedAtNeedsTheAnnotationGoneAndTheWorkloadServing(t *testing.T) {
	serving := WorkloadScale{Desired: 2, Ready: 2, Pods: []string{"a", "b"}}
	if ok, state := ResumedAt(serving, ScaleChain{Name: "so"}, true, 2); !ok {
		t.Fatalf("a resumed workload is not resumed: %s", state)
	}
	if ok, _ := ResumedAt(serving, ScaleChain{Name: "so", PausedReplicas: "2", Paused: true}, true, 2); ok {
		t.Fatal("a ScaledObject that still holds the count is resumed")
	}
	if ok, _ := ResumedAt(WorkloadScale{Desired: 2, Ready: 1, Pods: []string{"a", "b"}}, ScaleChain{Name: "so"}, true, 2); ok {
		t.Fatal("a workload with one ready pod of two is resumed")
	}
	if ok, _ := ResumedAt(serving, ScaleChain{Name: "so"}, true, 3); ok {
		t.Fatal("two pods resume a scale of three")
	}
}

func TestIdleAtZeroIsAZeroThatAFirstRequestCanWake(t *testing.T) {
	if ok, state := IdleAtZero(WorkloadScale{}, ScaleChain{Name: "so"}, true); !ok {
		t.Fatalf("an idle app at zero is not idle: %s", state)
	}
	if ok, _ := IdleAtZero(WorkloadScale{}, ScaleChain{Name: "so", PausedReplicas: "0", Paused: true}, true); ok {
		t.Fatal("a paused app counts as idle at zero, which no request may wake")
	}
	if ok, _ := IdleAtZero(WorkloadScale{}, ScaleChain{}, false); ok {
		t.Fatal("an app with no ScaledObject counts as wakeable from zero")
	}
	if ok, _ := IdleAtZero(WorkloadScale{Pods: []string{"a"}, Terminating: 1}, ScaleChain{Name: "so"}, true); ok {
		t.Fatal("an app with a pod is at zero")
	}
}

// pausedReads answers each read with the next of scales, then repeats the last.
func pausedReads(scales ...WorkloadScale) (func(context.Context) (WorkloadScale, error), *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context) (WorkloadScale, error) {
		n := int(calls.Add(1)) - 1
		if n >= len(scales) {
			n = len(scales) - 1
		}
		return scales[n], nil
	}, &calls
}

func answeringStatus(status int) (func(context.Context) (int, error), *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context) (int, error) {
		calls.Add(1)
		return status, nil
	}, &calls
}

func TestHoldAtZeroWatchesTheWholeHoldAndReturnsWhatTheURLAnswered(t *testing.T) {
	read, reads := pausedReads(WorkloadScale{})
	poke, pokes := answeringStatus(http.StatusServiceUnavailable)

	started := time.Now()
	statuses, err := HoldAtZero(context.Background(), "pause holds", 60*time.Millisecond, 10*time.Millisecond, read, poke)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 60*time.Millisecond {
		t.Fatalf("the hold ended after %s, before its 60ms", elapsed)
	}
	if pokes.Load() < 3 || reads.Load() < 3 {
		t.Fatalf("over 60ms every 10ms: %d pokes and %d reads", pokes.Load(), reads.Load())
	}
	if len(statuses) != int(pokes.Load()) {
		t.Fatalf("%d statuses for %d pokes", len(statuses), pokes.Load())
	}
	for _, status := range statuses {
		if status != http.StatusServiceUnavailable {
			t.Fatalf("statuses %v", statuses)
		}
	}
}

func TestHoldAtZeroFailsOnThePodThatWokeAndOnAnAnswerOnlyAnAppGives(t *testing.T) {
	woke, _ := pausedReads(WorkloadScale{}, WorkloadScale{}, WorkloadScale{Desired: 1, Pods: []string{"shop-app-6d9f"}})
	poke, _ := answeringStatus(http.StatusServiceUnavailable)
	_, err := HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, woke, poke)
	if err == nil || !strings.Contains(err.Error(), "shop-app-6d9f") || !strings.Contains(err.Error(), "pause holds") {
		t.Fatalf("a pod that came up during the pause: got %v, want an error naming the step and the pod", err)
	}

	idle, _ := pausedReads(WorkloadScale{})
	served, _ := answeringStatus(http.StatusOK)
	_, err = HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, idle, served)
	if err == nil || !strings.Contains(err.Error(), "200") {
		t.Fatalf("the paused URL answered 200: got %v", err)
	}

	broken := func(context.Context) (WorkloadScale, error) { return WorkloadScale{}, errors.New("connection refused") }
	_, err = HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, broken, poke)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("a read that failed: got %v", err)
	}
}

// The journey's budget ending before the hold did is a failure: a hold that was not watched to
// its end proves nothing about the pause.
func TestHoldAtZeroFailsWhenTheContextEndsFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	read, _ := pausedReads(WorkloadScale{})
	poke, _ := answeringStatus(http.StatusServiceUnavailable)
	if _, err := HoldAtZero(ctx, "pause holds", time.Second, 5*time.Millisecond, read, poke); err == nil {
		t.Fatal("a hold cut short by its context passed")
	}
}

func TestFirstRequestSendsOneRequestAndNeverRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("no available server"))
	}))
	defer server.Close()

	status, body, err := FirstRequest(context.Background(), server.Client(), server.URL+"/health", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusServiceUnavailable || string(body) != "no available server" || calls.Load() != 1 {
		t.Fatalf("got HTTP %d %q after %d requests, want the one 503 as it came", status, body, calls.Load())
	}
}

func TestFirstRequestFailsPastItsDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	done := make(chan error, 1)
	go func() {
		_, _, err := FirstRequest(context.Background(), server.Client(), server.URL+"/health", 50*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a request that outlived its deadline passed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the request was not given up within 2s, far past its 50ms deadline")
	}
}

func TestPodsThatLoggedNamesThePodsWhoseLogHoldsTheMarker(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 -n env-7f3a logs pod/p1 --all-containers": `{"msg":"listening"}`,
		"--context cell-1 -n env-7f3a logs pod/p2 --all-containers": `{"msg":"request","path":"/health","marker":"run-42"}`,
	})
	got, err := PodsThatLogged(context.Background(), kubectl, scaleWorkload, []string{"p1", "p2"}, "run-42")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"p2"}) {
		t.Fatalf("got %v, want [p2]", got)
	}

	if _, err := PodsThatLogged(context.Background(), kubectl, scaleWorkload, []string{"p1", "gone"}, "run-42"); err == nil {
		t.Fatal("a log that could not be read passed as a log without the marker")
	}
}

// The status of the API is where the journey reads the scale config it asked for and the release
// a change of scale must keep.
func TestScalingReadsTheScaleConfigAndTheActiveReleaseOfTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/engine/api/v1/projects/shop/status" || r.URL.Query().Get("env") != "production" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"active_release":{"id":"rel-1","status":"ACTIVE"},"scaling":{"replicas":0,"min":0,"max":2,"scaled_to_zero":true}}`))
	}))
	defer srv.Close()
	engine := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1")

	got, err := engine.Scaling(context.Background(), "shop", "production")
	if err != nil {
		t.Fatal(err)
	}
	want := ScalingState{ActiveReleaseID: "rel-1", Replicas: 0, Min: 0, Max: 2, ScaledToZero: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A status without a scaling block or an active release has nothing the journey can compare,
// which is an error, never a zero.
func TestScalingRefusesAStatusWithoutScaleOrRelease(t *testing.T) {
	for name, body := range map[string]string{
		"no scaling": `{"active_release":{"id":"rel-1"}}`,
		"no release": `{"scaling":{"replicas":2,"min":2,"max":2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer srv.Close()
			_, err := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1").Scaling(context.Background(), "shop", "production")
			if err == nil {
				t.Fatalf("%s: got no error", body)
			}
		})
	}
}

func TestScaleToZeroAsksForMinZeroAndTheMax(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/engine/api/v1/projects/shop/scale" || r.Header.Get("Idempotency-Key") == "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"status":"applied"}`))
	}))
	defer srv.Close()

	err := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1").ScaleToZero(context.Background(), "shop", "production", "app", 2)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"environment": "production", "app": "app", "min": float64(0), "max": float64(2)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
}

// Until develop has them, the pause, the resume and the plan the journey needs fail with the
// question they wait on, so the journey is red at that step and says why.
func TestMissingStepsFailWithTheirQuestion(t *testing.T) {
	engine := NewEngine(Env{CloudBaseURL: "http://127.0.0.1:1", HTTPClient: http.DefaultClient}, "token-1")
	for name, err := range map[string]error{
		"pause":  engine.PauseEnvironment(context.Background(), "shop", "production"),
		"resume": engine.ResumeEnvironment(context.Background(), "shop", "production"),
		"plan":   engine.PutTeamOnPlanForScale(context.Background(), "t1"),
	} {
		var missing *MissingCapability
		if !errors.As(err, &missing) || missing.Question == "" || !strings.Contains(err.Error(), missing.Question) {
			t.Fatalf("%s: got %v, want a MissingCapability that states its question", name, err)
		}
	}
}
