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
	if !IsConflict(err, "ENVIRONMENT_NOT_PAUSED") {
		t.Fatalf("a 409 ENVIRONMENT_NOT_PAUSED: got %v, want that conflict", err)
	}
	if IsConflict(err, "ENVIRONMENT_ALREADY_PAUSED") {
		t.Fatal("IsConflict took a 409 with another code for ENVIRONMENT_ALREADY_PAUSED")
	}
	for _, other := range []error{
		errors.New("HTTP 409 ENVIRONMENT_NOT_PAUSED"),
		&EngineRefusal{Status: http.StatusBadRequest, Body: `{"code":"ENVIRONMENT_NOT_PAUSED"}`},
		&EngineRefusal{Status: http.StatusConflict, Body: `the environment is not paused`},
		&EngineRefusal{Status: http.StatusConflict, Body: `{"detail":"ENVIRONMENT_NOT_PAUSED"}`},
	} {
		if IsConflict(other, "ENVIRONMENT_NOT_PAUSED") {
			t.Errorf("IsConflict took %v for the API's 409 ENVIRONMENT_NOT_PAUSED", other)
		}
	}
}

// A pause of a paused environment under a new key is refused with its own code.
func TestPauseEnvironmentTellsTheConflictOfAPausedEnvironment(t *testing.T) {
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"type":"about:blank","status":409,"code":"ENVIRONMENT_ALREADY_PAUSED","detail":"the environment is paused"}`))
	})
	_, err := engine.PauseEnvironment(context.Background(), "shop", "production", "another-key")
	if !IsConflict(err, "ENVIRONMENT_ALREADY_PAUSED") {
		t.Fatalf("got %v, want the 409 ENVIRONMENT_ALREADY_PAUSED", err)
	}
}

// listedEnvironments is the answer of GET /api/v1/environments around items, as the API
// writes it where preview slots are wired, which every cell environment is: an object whose
// environments field holds the list, beside permanent and previews.
func listedEnvironments(items string) string {
	return `{"environments":` + items + `,"permanent":` + items + `,"previews":[]}`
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
		_, _ = w.Write([]byte(listedEnvironments(environmentsBody)))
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
			engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(listedEnvironments(body))) })
			if _, err := engine.EnvironmentPauseState(context.Background(), "shop", "production"); err == nil {
				t.Fatalf("%s: got no error", body)
			}
		})
	}
}

// An answer without the environments list is an error, not an environment that is not listed.
func TestEnvironmentPauseStateRefusesAnAnswerWithoutTheList(t *testing.T) {
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"previews":[]}`)) })
	_, err := engine.EnvironmentPauseState(context.Background(), "shop", "production")
	if err == nil || !strings.Contains(err.Error(), "no environments list") {
		t.Fatalf("got %v, want an error saying the answer has no environments list", err)
	}
}

// A component carries a reason when it is not Ready; the reader keeps its name and state.
func TestEnvironmentPauseStateToleratesTheReasonOfAComponent(t *testing.T) {
	body := `[{"name":"production","project":"shop","status":"active","replicas_ready":0,"paused":false,` +
		`"components":[{"name":"app","state":"Ready"},{"name":"worker","state":"Stalled","reason":"ImagePullBackOff"}]}]`
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(listedEnvironments(body))) })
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
	engine := pauseServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(listedEnvironments(body))) })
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

func redeployBuild(app, image string, reused bool) Build {
	var b Build
	b.Status = "SUCCEEDED"
	b.Apps = append(b.Apps, BuildApp{Name: app, Image: image, ImageReused: reused})
	return b
}

func TestRedeployedTheSameImageAcceptsAReusedImageOfTheSameDigest(t *testing.T) {
	first := redeployBuild("web", "registry/t/p/web@sha256:aaa", false)
	second := redeployBuild("web", "registry/t/p/web@sha256:aaa", true)
	if err := RedeployedTheSameImage(first, second, "web"); err != nil {
		t.Fatalf("a reused image of the same digest: %v", err)
	}
}

func TestRedeployedTheSameImageRefusesARebuildAnotherDigestAndAMissingApp(t *testing.T) {
	first := redeployBuild("web", "registry/t/p/web@sha256:aaa", false)
	for name, second := range map[string]Build{
		"built again":    redeployBuild("web", "registry/t/p/web@sha256:aaa", false),
		"another digest": redeployBuild("web", "registry/t/p/web@sha256:bbb", true),
		"no image named": redeployBuild("web", "", true),
		"another app":    redeployBuild("api", "registry/t/p/web@sha256:aaa", true),
	} {
		if err := RedeployedTheSameImage(first, second, "web"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := RedeployedTheSameImage(redeployBuild("web", "", false), redeployBuild("web", "", true), "web"); err == nil {
		t.Error("a first build that names no image: accepted")
	}
}
