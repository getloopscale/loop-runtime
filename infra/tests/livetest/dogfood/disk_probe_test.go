// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeFill_ReturnsThePodThatTookTheRequest(t *testing.T) {
	var method, query string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, query = r.Method, r.URL.RawQuery
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"pod":"app-7d9f-abcde","mb":700}`))
	}))
	defer app.Close()

	pod, err := ProbeFill(context.Background(), app.Client(), app.URL, 700)

	if err != nil || pod != "app-7d9f-abcde" {
		t.Fatalf("ProbeFill = %q, %v", pod, err)
	}
	if method != http.MethodPost || query != "mb=700" {
		t.Errorf("request was %s ?%s", method, query)
	}
}

func TestProbeFill_FailsOnAnAppThatDoesNotFill(t *testing.T) {
	app := httptest.NewServer(http.NotFoundHandler())
	defer app.Close()
	if _, err := ProbeFill(context.Background(), app.Client(), app.URL, 1); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("ProbeFill error = %v, want one naming HTTP 404", err)
	}
}

func TestAppPods_ReadsPhaseReasonNodeAndRestarts(t *testing.T) {
	var args string
	kubectl := func(_ context.Context, a ...string) (string, error) {
		args = strings.Join(a, " ")
		return `{"items":[
		  {"metadata":{"name":"p1"},"spec":{"nodeName":"n1"},"status":{"phase":"Failed","reason":"Evicted","message":"Usage of EmptyDir volume \"tmp\" exceeds the limit \"512Mi\". "}},
		  {"metadata":{"name":"p2"},"spec":{"nodeName":"n1","priorityClassName":"loop-runtime-tenant-growth"},"status":{"phase":"Running","containerStatuses":[{"restartCount":2}]}}]}`, nil
	}
	pods, err := AppPods(context.Background(), kubectl, "cell-0", "ns", "proj-app")
	if err != nil {
		t.Fatal(err)
	}
	if args != "--context cell-0 -n ns get pods -l app=proj-app -o json" {
		t.Errorf("kubectl ran with %q", args)
	}
	if len(pods) != 2 || !pods[0].EvictedForDisk() || pods[1].EvictedForDisk() || pods[1].Restarts != 2 || pods[1].Node != "n1" ||
		pods[1].PriorityClass != "loop-runtime-tenant-growth" {
		t.Errorf("pods = %+v", pods)
	}
}

func TestPodState_EvictedForDiskIsOnlyADiskEviction(t *testing.T) {
	cases := map[string]PodState{
		"memory pressure": {Phase: "Failed", Reason: "Evicted", Message: "The node was low on resource: memory."},
		"running":         {Phase: "Running"},
	}
	for name, pod := range cases {
		if pod.EvictedForDisk() {
			t.Errorf("%s was taken as a disk eviction", name)
		}
	}
	limit := PodState{Phase: "Failed", Reason: "Evicted", Message: "Pod ephemeral local storage usage exceeds the total limit of containers 1Gi. "}
	if !limit.EvictedForDisk() {
		t.Error("a pod past its ephemeral storage limit was not taken as a disk eviction")
	}
}

func TestTenantPriorityClass_IsTheClassOfThePlanOnTheTenantCR(t *testing.T) {
	var args string
	kubectl := func(_ context.Context, a ...string) (string, error) {
		args = strings.Join(a, " ")
		return "pro", nil
	}
	class, err := TenantPriorityClass(context.Background(), kubectl, "core", "tn-1")
	if err != nil || class != "loop-runtime-tenant-growth" {
		t.Fatalf("TenantPriorityClass = %q, %v; want the pro plan's loop-runtime-tenant-growth", class, err)
	}
	if args != "--context core -n loop-runtime-system get tenants.runtime.getloopscale.com tn-1 -o jsonpath={.spec.plan}" {
		t.Errorf("kubectl ran with %q", args)
	}
}

func TestTenantPriorityClass_FailsOnATenantWithoutAPlan(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", nil }
	if _, err := TenantPriorityClass(context.Background(), kubectl, "core", "tn-1"); err == nil {
		t.Fatal("a Tenant CR without a plan gave a class")
	}
}
