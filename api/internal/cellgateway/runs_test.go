// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// fakeRuns is a store of workflow runs that records each call and answers as set.
type fakeRuns struct {
	mu      sync.Mutex
	calls   []string
	runs    map[string]ports.WorkflowRun
	due     []ports.DueRun
	refuse  error
	outcome ports.RunReportOutcome
	admit   bool
	reports []ports.RunCellReport
}

func newFakeRuns() *fakeRuns {
	return &fakeRuns{runs: map[string]ports.WorkflowRun{}, outcome: ports.RunReportAccepted}
}

func (f *fakeRuns) record(format string, args ...any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	return f.refuse
}

func (f *fakeRuns) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRuns) DueInCell(_ context.Context, cellID string, batch int) ([]ports.DueRun, error) {
	if err := f.record("due %s %d", cellID, batch); err != nil {
		return nil, err
	}
	return f.due, nil
}

func (f *fakeRuns) OpenInCell(_ context.Context, cellID, after string, batch int) ([]ports.OpenRun, error) {
	if err := f.record("open %s %q %d", cellID, after, batch); err != nil {
		return nil, err
	}
	return []ports.OpenRun{{RunID: gwRunID, Generation: 2, AckedGeneration: 1, JobUID: "job-1", DeadlineSlot: 5 * time.Second}}, nil
}

func (f *fakeRuns) Ack(_ context.Context, cellID, runID string, generation int, uid string) (ports.WorkflowRun, error) {
	return ports.WorkflowRun{}, f.record("ack %s %s %d %s", cellID, runID, generation, uid)
}

func (f *fakeRuns) Report(_ context.Context, r ports.RunCellReport) (ports.RunReportOutcome, error) {
	if err := f.record("report %s %s %d", r.CellID, r.RunID, r.Generation); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, r)
	return f.outcome, nil
}

func (f *fakeRuns) Admit(_ context.Context, runID, jobUID, podUID string) (bool, error) {
	return f.admit, f.record("admit %s %s %s", runID, jobUID, podUID)
}

func (f *fakeRuns) GetAcrossTenants(_ context.Context, runID string) (ports.WorkflowRun, error) {
	f.mu.Lock()
	run, ok := f.runs[runID]
	f.mu.Unlock()
	if !ok {
		return ports.WorkflowRun{}, fmt.Errorf("run %s: %w", runID, ports.ErrRunNotFound)
	}
	return run, f.record("get %s", runID)
}

const (
	gwRunID   = "2a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d"
	gwRunPath = "/v1/cell/runs/" + gwRunID
)

// The cell gets its due runs from the cell of its certificate only, and a stop carries the
// Job UID the API bound, which the agent needs once the WorkflowRun is gone (#1361). A
// create carries none.
func TestRunsDueCarriesTheBoundJobOnlyWithTheStop(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	const create, stop = "3a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d", "4a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d"
	g.runs.due = []ports.DueRun{
		{RunID: create, Generation: ports.RunCellCreate, DeadlineSlot: 30 * time.Second, Snapshot: []byte("s1")},
		{RunID: stop, Generation: ports.RunCellStop, DeadlineSlot: time.Second, Snapshot: []byte("s2"), Stage: 2,
			InputObjectKey: "k", InputObjectVersion: "v", InputDigest: "d"},
	}
	g.runs.runs[create] = ports.WorkflowRun{RunID: create, CellID: "cell-0", JobUID: "job-of-create"}
	g.runs.runs[stop] = ports.WorkflowRun{RunID: stop, CellID: "cell-0", JobUID: "job-of-stop"}
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	status, body, err := g.post(t, g.client(&cert), "/v1/cell/runs/due", `{"batch":4}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("due = %d %s, %v", status, body, err)
	}
	var got cellapi.RunsDueResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Runs) != 2 {
		t.Fatalf("due runs = %+v, want 2", got.Runs)
	}
	if c := got.Runs[0]; c.BoundJobUID != "" || c.Input != nil || c.DeadlineSlotMillis != 30000 {
		t.Errorf("the create = %+v, want no bound Job, no input and a 30000 ms slot", c)
	}
	if c := got.Runs[1]; c.BoundJobUID != "job-of-stop" || c.Input == nil || *c.Input != (cellapi.RunInput{ObjectKey: "k", ObjectVersion: "v", Digest: "d"}) {
		t.Errorf("the stop = %+v, want the bound Job job-of-stop and the input", c)
	}
	if calls := g.runs.recorded(); calls[0] != "due cell-0 4" {
		t.Errorf("the store was asked %q, want the due runs of cell-0", calls)
	}
}

// The open runs are the certificate cell's, paged by run ID, each with its bound Job.
func TestRunsOpenListsTheCertificateCellsRuns(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	status, body, err := g.post(t, g.client(&cert), "/v1/cell/runs/open", `{"after_run_id":"1a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d","batch":3}`)
	want := `{"runs":[{"run_id":"` + gwRunID + `","generation":2,"acked_generation":1,"bound_job_uid":"job-1","deadline_slot_ms":5000}]}` + "\n"
	if err != nil || status != http.StatusOK || string(body) != want {
		t.Fatalf("open = %d %s, %v; want %s", status, body, err, want)
	}
	if calls := g.runs.recorded(); calls[0] != `open cell-0 "1a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d" 3` {
		t.Fatalf("the store was asked %q", calls)
	}
}

// The start gate admits a pod only for a run of the certificate's cell: the store's gate
// does not know cells, so a pod of another cell's run never reaches it.
func TestRunAdmissionRefusesARunOfAnotherCell(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-1": "active"})
	g.runs.runs[gwRunID] = ports.WorkflowRun{RunID: gwRunID, CellID: "cell-1"}
	g.runs.admit = true
	cert0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	cert1, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-1"))
	const admission = `{"job_uid":"job-1","pod_uid":"pod-1"}`

	status, body, err := g.post(t, g.client(&cert0), gwRunPath+"/admit", admission)
	if err != nil || status != http.StatusNotFound || !strings.Contains(string(body), cellapi.CodeRunNotFound) {
		t.Fatalf("admission from cell-0 = %d %s, %v; want 404 %s", status, body, err, cellapi.CodeRunNotFound)
	}
	for _, c := range g.runs.recorded() {
		if strings.HasPrefix(c, "admit") {
			t.Fatalf("the store's gate was asked %q for another cell's run", c)
		}
	}
	status, body, err = g.post(t, g.client(&cert1), gwRunPath+"/admit", admission)
	if err != nil || status != http.StatusOK || string(body) != "{\"admitted\":true}\n" {
		t.Fatalf("admission from cell-1 = %d %s, %v; want admitted", status, body, err)
	}
}

// Each run route names the certificate's cell to the store, and each refusal of the store
// reaches the agent as the code it acts on: a busy store or an environment that recovers is
// unavailable with Retry-After, so the agent sends the same request again.
func TestRunRoutesAnswerTheStoreRefusals(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	c := g.client(&cert)
	report := `{"generation":2,"report_id":"5a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d","stamp_slot":7,"job_condition":"none","condition_lost":false,"pods":[{"uid":"p","job_uid":"j","outcome":"succeeded"}]}`
	for _, tc := range []struct {
		refuse      error
		status      int
		code        string
		retryAfter  bool
		description string
	}{
		{nil, http.StatusOK, "", false, "accepted"},
		{ports.ErrRunInvalidRequest, http.StatusBadRequest, cellapi.CodeInvalidRequest, false, "malformed"},
		{ports.ErrRunNotFound, http.StatusNotFound, cellapi.CodeRunNotFound, false, "not in the cell"},
		{ports.ErrRunIntegrity, http.StatusConflict, cellapi.CodeRunIntegrity, false, "contradiction"},
		{ports.ErrRunBusy, http.StatusServiceUnavailable, cellapi.CodeUnavailable, true, "busy"},
		{ports.ErrRunEnvironmentRecovering, http.StatusServiceUnavailable, cellapi.CodeUnavailable, true, "recovering"},
		{errors.New("connection reset"), http.StatusServiceUnavailable, cellapi.CodeUnavailable, false, "store down"},
	} {
		g.runs.refuse = tc.refuse
		for _, req := range []struct{ path, body string }{
			{gwRunPath + "/acknowledge", `{"generation":1,"workflow_run_uid":"wr"}`},
			{gwRunPath + "/report", report},
		} {
			resp, err := c.Post(g.url+req.path, "application/json", strings.NewReader(req.body))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status || (tc.code != "" && !strings.Contains(string(body), `"code":"`+tc.code+`"`)) {
				t.Errorf("%s %s = %d %s, want %d %s", tc.description, req.path, resp.StatusCode, body, tc.status, tc.code)
			}
			if got := resp.Header.Get("Retry-After") != ""; got != tc.retryAfter {
				t.Errorf("%s %s: Retry-After set = %v, want %v", tc.description, req.path, got, tc.retryAfter)
			}
		}
	}
	calls := g.runs.recorded()
	if calls[0] != "ack cell-0 "+gwRunID+" 1 wr" || calls[1] != "report cell-0 "+gwRunID+" 2" {
		t.Fatalf("the store was asked %q, want the run of the path in cell-0", calls[:2])
	}
	g.runs.mu.Lock()
	r := g.runs.reports[0]
	g.runs.mu.Unlock()
	if r.ReportID != "5a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d" || r.StampSlot != 7 || len(r.Pods) != 1 || r.Pods[0].Outcome != ports.PodSucceeded {
		t.Fatalf("the store got the report %+v", r)
	}
}

// Ahead and stale are answers of a report, not refusals: the agent acts on them.
func TestRunReportAnswersAheadAndStaleAsOutcomes(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	for _, outcome := range []ports.RunReportOutcome{ports.RunReportAhead, ports.RunReportStale, ports.RunReportAccepted} {
		g.runs.outcome = outcome
		status, body, err := g.post(t, g.client(&cert), gwRunPath+"/report", `{"generation":1,"report_id":"x","stamp_slot":1,"job_condition":"none","condition_lost":false,"pods":[]}`)
		if err != nil || status != http.StatusOK || string(body) != `{"outcome":"`+string(outcome)+`"}`+"\n" {
			t.Errorf("report answered %s = %d %s, %v", outcome, status, body, err)
		}
	}
}

// A report above MaxRunPods pods is refused before the store, and a report's body may be as
// large as its own bound, above the 4 KiB of the other routes.
func TestRunReportBounds(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	uid := strings.Repeat("u", 128)
	pods := func(n int) string {
		var ps []string
		for range n {
			ps = append(ps, `{"uid":"`+uid+`","job_uid":"`+uid+`","outcome":"succeeded"}`)
		}
		return `{"generation":1,"report_id":"x","stamp_slot":1,"job_condition":"none","condition_lost":false,"pods":[` + strings.Join(ps, ",") + `]}`
	}
	status, body, err := g.post(t, g.client(&cert), gwRunPath+"/report", pods(cellapi.MaxRunPods))
	if err != nil || status != http.StatusOK {
		t.Fatalf("a report of %d pods = %d %s, %v", cellapi.MaxRunPods, status, body, err)
	}
	before := len(g.runs.recorded())
	status, _, err = g.post(t, g.client(&cert), gwRunPath+"/report", pods(cellapi.MaxRunPods+1))
	if err != nil || status != http.StatusBadRequest {
		t.Fatalf("a report of %d pods = %d, %v; want 400", cellapi.MaxRunPods+1, status, err)
	}
	if after := len(g.runs.recorded()); after != before {
		t.Fatalf("the store was asked %d more times for a refused report", after-before)
	}
}

// The gateway does not start without the store of workflow runs: the run routes would
// answer nothing.
func TestGatewayRefusesAConfigWithoutTheRunStore(t *testing.T) {
	g := startGateway(t, registry{})
	cfg := cellgateway.Config{
		TrustDomain: trustDomain, ClientCAs: func() (*x509.CertPool, error) { return x509.NewCertPool(), nil },
		MaxConnectionAge: time.Second, Registry: registry{}, Outbox: g.outbox, Lease: time.Second, MaxBatch: 1,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if _, err := cellgateway.NewServer(cfg); err == nil {
		t.Fatal("a gateway without the store of workflow runs was built")
	}
}
