// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const runID = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"

// The run routes go to their paths with the contract's bodies, and each answer's outcome
// reaches the agent: ahead and stale are not errors, because the agent acts on them.
func TestClientSendsEachRunRequestOfTheContract(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	ctx := context.Background()
	g.answer("/v1/cell/runs/due", http.StatusOK, `{"runs":[{"run_id":"`+runID+`","generation":2,"bound_job_uid":"job-1","snapshot":"c25hcA=="}]}`)
	g.answer("/v1/cell/runs/"+runID+"/acknowledge", http.StatusOK, `{"outcome":"acknowledged"}`)
	g.answer("/v1/cell/runs/"+runID+"/admit", http.StatusOK, `{"admitted":true}`)

	runs, err := c.RunsDue(ctx, 4)
	if err != nil || len(runs) != 1 || runs[0].BoundJobUID != "job-1" || string(runs[0].Snapshot) != "snap" {
		t.Fatalf("RunsDue = %+v, %v", runs, err)
	}
	if err := c.AcknowledgeRun(ctx, runID, cellapi.RunAcknowledgement{Generation: 1, WorkflowRunUID: "wr-1"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.AdmitRunPod(ctx, runID, cellapi.RunAdmission{JobUID: "job-1", PodUID: "pod-1"}); err != nil || !ok {
		t.Fatalf("AdmitRunPod = %v, %v", ok, err)
	}
	for _, outcome := range []string{cellapi.OutcomeAccepted, cellapi.OutcomeRunAhead, cellapi.OutcomeRunStale} {
		g.answer("/v1/cell/runs/"+runID+"/report", http.StatusOK, `{"outcome":"`+outcome+`"}`)
		got, err := c.ReportRun(ctx, runID, cellapi.RunReport{Generation: 1, JobCondition: cellapi.JobConditionNone})
		if err != nil || got != outcome {
			t.Fatalf("ReportRun = %q, %v; want %q", got, err, outcome)
		}
	}
	g.answer("/v1/cell/runs/"+runID+"/report", http.StatusOK, `{"outcome":"acknowledged"}`)
	if _, err := c.ReportRun(ctx, runID, cellapi.RunReport{Generation: 1}); !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("an outcome a report never has = %v, want ErrUnavailable", err)
	}

	got := g.requests()
	want := []struct{ path, body string }{
		{"/v1/cell/runs/due", `{"batch":4}`},
		{"/v1/cell/runs/" + runID + "/acknowledge", `{"generation":1,"workflow_run_uid":"wr-1"}`},
		{"/v1/cell/runs/" + runID + "/admit", `{"job_uid":"job-1","pod_uid":"pod-1"}`},
	}
	for i, w := range want {
		if got[i].path != w.path || string(got[i].body) != w.body {
			t.Errorf("request %d = %s %s, want %s %s", i, got[i].path, got[i].body, w.path, w.body)
		}
	}
}

// A report of MaxRunPods pods with every UID at the 128 bytes the API holds fits the bound
// of a report's body, and the gateway applies that bound to the report route only.
func TestTheLargestRunReportFitsItsBound(t *testing.T) {
	uid := strings.Repeat("u", 128)
	r := cellapi.RunReport{
		Generation: 2, ReportID: runID, StampSlot: 1 << 62, WorkflowRunUID: uid, PersistedJobUID: uid,
		JobAtName: uid, JobCondition: cellapi.JobConditionComplete, ConditionOf: uid,
	}
	for range cellapi.MaxRunPods {
		r.Pods = append(r.Pods, cellapi.RunPod{UID: uid, JobUID: uid, Outcome: cellapi.PodOutcomeSucceeded})
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/cell/runs/" + runID + "/report"
	if limit := cellapi.MaxRequestBytesOf(path); len(raw) > limit {
		t.Fatalf("the largest report has %d bytes, above the bound %d of %s", len(raw), limit, path)
	}
	if got := cellapi.MaxRequestBytesOf("/v1/cell/runs/" + runID + "/admit"); got != cellapi.MaxRequestBytes {
		t.Fatalf("the admit route's bound = %d, want %d", got, cellapi.MaxRequestBytes)
	}
}

// The client refuses to send a report above MaxRunPods pods rather than have the gateway
// refuse it after the fact.
func TestClientRefusesAReportAboveTheMaxPods(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	r := cellapi.RunReport{Generation: 1, JobCondition: cellapi.JobConditionNone, Pods: make([]cellapi.RunPod, cellapi.MaxRunPods+1)}
	if _, err := c.ReportRun(context.Background(), runID, r); err == nil || errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("ReportRun of %d pods = %v, want a refusal of the client", len(r.Pods), err)
	}
	if n := len(g.requests()); n != 0 {
		t.Fatalf("the client sent %d requests, want none", n)
	}
}
