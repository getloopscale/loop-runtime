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

func answeringPaused(answer PausedRouteAnswer) (func(context.Context) PausedRouteAnswer, *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context) PausedRouteAnswer {
		calls.Add(1)
		return answer
	}, &calls
}

var pausedAnswer = PausedRouteAnswer{Status: http.StatusServiceUnavailable, RetryAfter: "30", State: "paused"}

func TestHoldAtZeroWatchesTheWholeHoldAndReturnsWhatTheURLAnswered(t *testing.T) {
	read, reads := pausedReads(WorkloadScale{})
	ask, asks := answeringPaused(pausedAnswer)

	started := time.Now()
	answers, err := HoldAtZero(context.Background(), "pause holds", 60*time.Millisecond, 10*time.Millisecond, read, ask)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 60*time.Millisecond {
		t.Fatalf("the hold ended after %s, before its 60ms", elapsed)
	}
	if asks.Load() < 3 || reads.Load() < 3 {
		t.Fatalf("over 60ms every 10ms: %d requests and %d reads", asks.Load(), reads.Load())
	}
	if len(answers) != int(asks.Load()) {
		t.Fatalf("%d answers for %d requests", len(answers), asks.Load())
	}
	for _, a := range answers {
		if a != pausedAnswer {
			t.Fatalf("answers %v", answers)
		}
	}
}

func TestHoldAtZeroFailsOnThePodThatWokeAndOnAnAnswerThatIsNotPaused(t *testing.T) {
	woke, _ := pausedReads(WorkloadScale{}, WorkloadScale{}, WorkloadScale{Desired: 1, Pods: []string{"shop-app-6d9f"}})
	ask, _ := answeringPaused(pausedAnswer)
	_, err := HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, woke, ask)
	if err == nil || !strings.Contains(err.Error(), "shop-app-6d9f") || !strings.Contains(err.Error(), "pause holds") {
		t.Fatalf("a pod that came up during the pause: got %v, want an error naming the step and the pod", err)
	}

	idle, _ := pausedReads(WorkloadScale{})
	served, _ := answeringPaused(PausedRouteAnswer{Status: http.StatusOK})
	_, err = HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, idle, served)
	if err == nil || !strings.Contains(err.Error(), "200") {
		t.Fatalf("the paused URL answered 200: got %v", err)
	}

	broken := func(context.Context) (WorkloadScale, error) { return WorkloadScale{}, errors.New("connection refused") }
	_, err = HoldAtZero(context.Background(), "pause holds", time.Second, 5*time.Millisecond, broken, ask)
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
	ask, _ := answeringPaused(pausedAnswer)
	if _, err := HoldAtZero(ctx, "pause holds", time.Second, 5*time.Millisecond, read, ask); err == nil {
		t.Fatal("a hold cut short by its context passed")
	}
}

// A paused URL answers 503 with Retry-After and X-Loopscale-State: paused, and nothing else.
func TestJudgePausedAnswerAcceptsOnlyThePausedAnswer(t *testing.T) {
	cases := map[string]struct {
		answer PausedRouteAnswer
		ok     bool
	}{
		"paused, seconds":       {pausedAnswer, true},
		"paused, an HTTP date":  {PausedRouteAnswer{Status: 503, RetryAfter: "Fri, 25 Dec 2026 21:00:00 GMT", State: "paused"}, true},
		"served":                {PausedRouteAnswer{Status: 200, RetryAfter: "30", State: "paused"}, false},
		"a 502":                 {PausedRouteAnswer{Status: 502, RetryAfter: "30", State: "paused"}, false},
		"no Retry-After":        {PausedRouteAnswer{Status: 503, State: "paused"}, false},
		"a Retry-After of junk": {PausedRouteAnswer{Status: 503, RetryAfter: "soon", State: "paused"}, false},
		"no state":              {PausedRouteAnswer{Status: 503, RetryAfter: "30"}, false},
		"another state":         {PausedRouteAnswer{Status: 503, RetryAfter: "30", State: "starting"}, false},
		"no answer":             {PausedRouteAnswer{Problem: "connection reset"}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if err := JudgePausedAnswer(c.answer); (err == nil) != c.ok {
				t.Fatalf("JudgePausedAnswer(%+v) = %v, want ok=%v", c.answer, err, c.ok)
			}
		})
	}
}

func TestAskPausedRouteKeepsTheStatusAndBothHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.Header().Set("x-loopscale-state", "paused")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	got := AskPausedRoute(context.Background(), server.Client(), server.URL+"/version", time.Second)
	if got != pausedAnswer {
		t.Fatalf("got %+v, want %+v", got, pausedAnswer)
	}

	// What the route says is kept as it came, so the judge sees another state.
	starting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(PausedStateHeader, "starting")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer starting.Close()
	if got := AskPausedRoute(context.Background(), starting.Client(), starting.URL, time.Second); got.State != "starting" || got.RetryAfter != "" {
		t.Fatalf("got %+v, want the state starting and no Retry-After", got)
	}

	server.Close()
	if got := AskPausedRoute(context.Background(), server.Client(), server.URL+"/version", time.Second); got.Problem == "" || got.Status != 0 {
		t.Fatalf("a closed server: got %+v, want a problem and no status", got)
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

func pauseServer(t *testing.T, handler http.HandlerFunc) *Engine {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1")
}

// A pause is POST /pause with the environment, under the caller's Idempotency-Key, answered 202
// with the operation it queued.
func TestPauseEnvironmentSendsTheKeyAndReadsTheQueuedOperation(t *testing.T) {
	var keys []string
	var bodies []map[string]any
	engine := pauseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/engine/api/v1/projects/shop/pause" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"operation_id":"op-1","environment":"production","status":"pending"}`))
	})

	got, err := engine.PauseEnvironment(context.Background(), "shop", "production", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (PauseAnswer{OperationID: "op-1", Environment: "production", Status: "pending"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(keys, []string{"key-1"}) || !reflect.DeepEqual(bodies, []map[string]any{{"environment": "production"}}) {
		t.Fatalf("sent keys %v and bodies %v", keys, bodies)
	}
}

// A 202 that names no operation is not an accepted pause.
func TestPauseEnvironmentRefusesAnAnswerWithoutAnOperation(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"no operation": {http.StatusAccepted, `{"environment":"production","status":"pending"}`},
		"a 200":        {http.StatusOK, `{"operation_id":"op-1","environment":"production","status":"pending"}`},
		"another env":  {http.StatusAccepted, `{"operation_id":"op-1","environment":"staging","status":"pending"}`},
	} {
		t.Run(name, func(t *testing.T) {
			engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(answer.status)
				_, _ = w.Write([]byte(answer.body))
			})
			if _, err := engine.PauseEnvironment(context.Background(), "shop", "production", "key-1"); err == nil {
				t.Fatalf("%d %s was taken for a pause", answer.status, answer.body)
			}
		})
	}
}

func TestResumeEnvironmentReadsTheOperationAndTellsAConflict(t *testing.T) {
	engine := pauseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/engine/api/v1/projects/shop/resume" || r.Header.Get("Idempotency-Key") == "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"operation_id":"op-2","environment":"production","status":"pending"}`))
	})
	got, err := engine.ResumeEnvironment(context.Background(), "shop", "production")
	if err != nil || got.OperationID != "op-2" {
		t.Fatalf("got %+v, %v", got, err)
	}

	engine = pauseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"ENVIRONMENT_NOT_PAUSED"}`))
	})
	_, err = engine.ResumeEnvironment(context.Background(), "shop", "production")
	if !IsConflict(err) {
		t.Fatalf("a 409: got %v, want a conflict", err)
	}
	if IsConflict(errors.New("HTTP 409")) || IsConflict(&EngineRefusal{Status: http.StatusBadRequest}) {
		t.Fatal("IsConflict took an error that is not the API's 409")
	}
}

const environmentsBody = `[
  {"name":"production","project":"other","paused":false,"components":[{"name":"app","state":"Ready"}]},
  {"name":"production","project":"shop","paused":true,"components":[{"name":"app","state":"Paused"},{"name":"worker","state":"Paused"}]},
  {"name":"preview","project":"shop","paused":false}
]`

func TestEnvironmentPauseStateReadsTheProjectsEnvironment(t *testing.T) {
	engine := pauseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/engine/api/v1/environments" || r.URL.Query().Get("project") != "shop" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(environmentsBody))
	})
	got, err := engine.EnvironmentPauseState(context.Background(), "shop", "production")
	if err != nil {
		t.Fatal(err)
	}
	want := EnvironmentPause{Paused: true, States: map[string]string{"app": "Paused", "worker": "Paused"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// An environment that is not listed, or a listing without the paused field, is an error: false
// would read as "not paused" when the API said nothing.
func TestEnvironmentPauseStateRefusesWhatTheAPIDidNotSay(t *testing.T) {
	for name, body := range map[string]string{
		"not listed":   `[{"name":"preview","project":"shop","paused":false}]`,
		"no paused":    `[{"name":"production","project":"shop","components":[{"name":"app","state":"Ready"}]}]`,
		"no component": `[{"name":"production","project":"shop","paused":true}]`,
		"no state":     `[{"name":"production","project":"shop","paused":true,"components":[{"name":"app"}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
			if _, err := engine.EnvironmentPauseState(context.Background(), "shop", "production"); err == nil {
				t.Fatalf("%s: got no error", body)
			}
		})
	}
}

// A component carries a reason when it is not Ready; the reader keeps its name and state.
func TestEnvironmentPauseStateToleratesTheReasonOfAComponent(t *testing.T) {
	body := `[{"name":"production","project":"shop","status":"active","replicas_ready":0,"paused":false,` +
		`"components":[{"name":"app","state":"Ready"},{"name":"worker","state":"Stalled","reason":"ImagePullBackOff"}]}]`
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	got, err := engine.EnvironmentPauseState(context.Background(), "shop", "production")
	if err != nil {
		t.Fatal(err)
	}
	want := EnvironmentPause{Paused: false, States: map[string]string{"app": "Ready", "worker": "Stalled"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A state outside Ready, Progressing, Stalled, Unknown and Paused is an error that names it:
// a new value of the API must not read as "not paused".
func TestEnvironmentPauseStateFailsOnAStateItDoesNotKnow(t *testing.T) {
	body := `[{"name":"production","project":"shop","paused":true,"components":[{"name":"app","state":"Hibernating"}]}]`
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	_, err := engine.EnvironmentPauseState(context.Background(), "shop", "production")
	if err == nil || !strings.Contains(err.Error(), "Hibernating") {
		t.Fatalf("got %v, want an error naming the state Hibernating", err)
	}
}

func TestAllPausedNeedsTheEnvironmentAndEveryComponentPaused(t *testing.T) {
	cases := map[string]struct {
		pause EnvironmentPause
		want  bool
	}{
		"paused":              {EnvironmentPause{Paused: true, States: map[string]string{"app": "Paused", "worker": "Paused"}}, true},
		"one still Ready":     {EnvironmentPause{Paused: true, States: map[string]string{"app": "Paused", "worker": "Ready"}}, false},
		"components only":     {EnvironmentPause{Paused: false, States: map[string]string{"app": "Paused"}}, false},
		"no component listed": {EnvironmentPause{Paused: true}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, state := AllPaused(c.pause)
			if got != c.want || state == "" {
				t.Fatalf("AllPaused(%+v) = %v (%q), want %v", c.pause, got, state, c.want)
			}
		})
	}
}

const interceptorRoutesCommand = "--context cell-1 -n env-7f3a get interceptorroutes.http.keda.sh -o json"

// The journey reads the minimum and the HTTP trigger of the canonical ScaledObject: together with
// the InterceptorRoute the trigger names, they are what a switch to HTTP at zero adds.
func TestCanonicalScaledObjectReadsTheMinimumAndTheRouteOfItsHTTPTrigger(t *testing.T) {
	item := scaledObjectItem("shop-app-so", "u-so", scaleName, nil)
	item["spec"].(map[string]any)["minReplicaCount"] = 0
	item["spec"].(map[string]any)["triggers"] = []any{
		map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "80"}},
		map[string]any{"type": "external-push", "metadata": map[string]any{
			"scalerAddress": "keda-add-ons-http-external-scaler.keda:9090", "interceptorRoute": "shop-app",
		}},
	}
	fixed := scaledObjectItem("shop-app-so", "u-so", scaleName, nil)
	fixed["spec"].(map[string]any)["minReplicaCount"] = 2
	// A trigger of another type that names a route is not the HTTP trigger: only the add-on's
	// external-push scaler counts the requests of an InterceptorRoute.
	fixed["spec"].(map[string]any)["triggers"] = []any{
		map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "80"}},
		map[string]any{"type": "external", "metadata": map[string]any{"scalerAddress": "elsewhere:9090", "interceptorRoute": "shop-app"}},
	}
	for name, c := range map[string]struct {
		item map[string]any
		want ScaleChain
	}{
		"HTTP at zero": {item, ScaleChain{Name: "shop-app-so", UID: "u-so", MinReplicas: 0, InterceptorRoute: "shop-app"}},
		"fixed at two": {fixed, ScaleChain{Name: "shop-app-so", UID: "u-so", MinReplicas: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			kubectl := answeringKubectl(map[string]string{scaledObjectsCommand: scaleJSON(t, map[string]any{"items": []any{c.item}})})
			chain, found, err := CanonicalScaledObject(context.Background(), kubectl, scaleWorkload)
			if err != nil {
				t.Fatal(err)
			}
			if !found || chain != c.want {
				t.Fatalf("got %+v found=%v, want %+v", chain, found, c.want)
			}
		})
	}
}

func TestInterceptorRoutesListsTheRoutesOfTheNamespace(t *testing.T) {
	route := func(name string) map[string]any { return map[string]any{"metadata": map[string]any{"name": name}} }
	kubectl := answeringKubectl(map[string]string{
		interceptorRoutesCommand: scaleJSON(t, map[string]any{"items": []any{route("shop-app"), route("other-app")}}),
	})
	got, err := InterceptorRoutes(context.Background(), kubectl, scaleWorkload)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"other-app", "shop-app"}) {
		t.Fatalf("got %v, want [other-app shop-app]", got)
	}

	if _, err := InterceptorRoutes(context.Background(), answeringKubectl(nil), scaleWorkload); err == nil {
		t.Fatal("a list that could not be read passed as a namespace with no route")
	}
}

// A revision that switches to HTTP at zero is certified only with the whole switch on the cell:
// the canonical ScaledObject at a minimum of 0 with its HTTP trigger, and the InterceptorRoute
// that trigger counts. Any one of them missing is a switch that is not there yet.
func TestSwitchedToHTTPAtZeroNeedsTheMinimumTheTriggerAndItsRoute(t *testing.T) {
	switched := ScaleChain{Name: "so", UID: "u", MinReplicas: 0, InterceptorRoute: "shop-app"}
	cases := map[string]struct {
		chain  ScaleChain
		found  bool
		routes []string
		want   bool
	}{
		"switched":               {switched, true, []string{"shop-app"}, true},
		"no ScaledObject":        {switched, false, []string{"shop-app"}, false},
		"still at the old floor": {ScaleChain{Name: "so", MinReplicas: 2, InterceptorRoute: "shop-app"}, true, []string{"shop-app"}, false},
		"no HTTP trigger":        {ScaleChain{Name: "so"}, true, []string{"shop-app"}, false},
		"no InterceptorRoute":    {switched, true, nil, false},
		"another app's route":    {switched, true, []string{"other-app"}, false},
		"paused":                 {ScaleChain{Name: "so", InterceptorRoute: "shop-app", PausedReplicas: "0", Paused: true}, true, []string{"shop-app"}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, state := SwitchedToHTTPAtZero(c.chain, c.found, c.routes)
			if got != c.want || state == "" {
				t.Fatalf("SwitchedToHTTPAtZero = %v (%q), want %v", got, state, c.want)
			}
		})
	}
}

func TestReleaseEnvironmentUIDIsTheKeyOfTheBarrierRecord(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 -n env-7f3a get environmentreleases.runtime.getloopscale.com release -o json": scaleJSON(t, map[string]any{
			"kind": "EnvironmentRelease", "spec": map[string]any{"revision": 4, "identity": map[string]any{"environmentUID": "env-uid-1"}},
		}),
	})
	got, err := ReleaseEnvironmentUID(context.Background(), kubectl, scaleCell, scaleNamespace)
	if err != nil || got != "env-uid-1" {
		t.Fatalf("got %q, %v, want env-uid-1", got, err)
	}

	empty := answeringKubectl(map[string]string{
		"--context cell-1 -n env-7f3a get environmentreleases.runtime.getloopscale.com release -o json": `{"kind":"EnvironmentRelease","spec":{"revision":4}}`,
	})
	if _, err := ReleaseEnvironmentUID(context.Background(), empty, scaleCell, scaleNamespace); err == nil {
		t.Fatal("a release that names no environment UID passed")
	}
}

const barrierRecordCommand = "--context cell-1 -n loop-runtime-system get configmap barrier-env-uid-1 -o json"

func TestReadDeliveryRootsReadsTheConfirmedAndTheCandidateRevision(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		barrierRecordCommand: scaleJSON(t, map[string]any{"data": map[string]string{
			"generation": "1", "phase": "Open",
			"roots": `{"namespace":"env-7f3a","confirmed":3,"candidate":4,"snapshots":{},"roots":{}}`,
		}}),
	})
	got, err := ReadDeliveryRoots(context.Background(), kubectl, scaleCell, "env-uid-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (DeliveryRoots{Confirmed: 3, Candidate: 4}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	for name, raw := range map[string]string{
		"no roots key":     scaleJSON(t, map[string]any{"data": map[string]string{"generation": "1"}}),
		"roots not JSON":   scaleJSON(t, map[string]any{"data": map[string]string{"roots": "{"}}),
		"record not found": "",
	} {
		t.Run(name, func(t *testing.T) {
			answers := map[string]string{}
			if raw != "" {
				answers[barrierRecordCommand] = raw
			}
			_, err := ReadDeliveryRoots(context.Background(), answeringKubectl(answers), scaleCell, "env-uid-1")
			if err == nil {
				t.Fatal("got no error")
			}
			if name == "no roots key" && !strings.Contains(err.Error(), "holds no roots") {
				t.Fatalf("the error does not say the record holds no roots: %v", err)
			}
		})
	}
}

// Reads made before the roots record prove the candidate's content only while the record does
// not yet name the revision confirmed. A record that does is a read after the Confirm, and the
// verdict is a failure, never a pass: what the cell held then may have come after activation.
func TestBeforeConfirmFailsAReadAfterTheConfirm(t *testing.T) {
	if err := BeforeConfirm(4, DeliveryRoots{Confirmed: 3, Candidate: 4}); err != nil {
		t.Fatalf("a certified candidate not yet confirmed: %v", err)
	}
	for name, roots := range map[string]DeliveryRoots{
		"already confirmed":        {Confirmed: 4},
		"confirmed and superseded": {Confirmed: 5, Candidate: 6},
	} {
		t.Run(name, func(t *testing.T) {
			err := BeforeConfirm(4, roots)
			if !errors.Is(err, errReadAfterConfirm) || !strings.Contains(err.Error(), "read after Confirm, cannot prove pre-Confirm content") {
				t.Fatalf("got %v, want the read after Confirm", err)
			}
		})
	}
	for name, roots := range map[string]DeliveryRoots{
		"another candidate": {Confirmed: 3, Candidate: 5},
		"no candidate":      {Confirmed: 3},
	} {
		t.Run(name, func(t *testing.T) {
			err := BeforeConfirm(4, roots)
			if err == nil || errors.Is(err, errReadAfterConfirm) {
				t.Fatalf("got %v, want an error that the record does not name revision 4 as its candidate", err)
			}
		})
	}
}
