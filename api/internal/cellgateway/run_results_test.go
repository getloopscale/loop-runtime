// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/runresults"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// recordingResults records what the gateway asked the results service, and answers with
// err when it is set.
type recordingResults struct {
	mu        sync.Mutex
	producers []runresults.Producer
	bodies    []string
	declared  []string
	err       error
	created   bool
	input     string
}

func (r *recordingResults) Put(_ context.Context, p runresults.Producer, up runresults.Upload) (runresults.Recorded, error) {
	body, err := io.ReadAll(up.Body)
	if err != nil {
		return runresults.Recorded{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.producers = append(r.producers, p)
	r.bodies = append(r.bodies, string(body))
	r.declared = append(r.declared, fmt.Sprintf("%d %s", up.DeclaredSize, up.DeclaredDigest))
	if r.err != nil {
		return runresults.Recorded{}, r.err
	}
	return runresults.Recorded{OutputID: "out-1", ObjectVersion: "v1", SizeBytes: int64(len(body)), Digest: strings.Repeat("a", 64), Created: r.created}, nil
}

func (r *recordingResults) Input(_ context.Context, p runresults.Producer) (runresults.Input, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.producers = append(r.producers, p)
	if r.err != nil {
		return runresults.Input{}, r.err
	}
	return runresults.Input{Body: io.NopCloser(strings.NewReader(r.input)), SizeBytes: int64(len(r.input)), Digest: strings.Repeat("b", 64)}, nil
}

func (r *recordingResults) asked() []runresults.Producer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runresults.Producer(nil), r.producers...)
}

const runID = "6f1d2c3b-0000-4000-8000-000000000001"

func (g *gateway) putOutput(t *testing.T, c *http.Client, path string, headers map[string]string, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, g.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func podHeaders() map[string]string {
	return map[string]string{
		cellapi.HeaderRunID: runID, cellapi.HeaderJobUID: "job-1", cellapi.HeaderPodUID: "pod-1",
		cellapi.HeaderOutputDigest: "sha256:" + strings.Repeat("c", 64),
	}
}

func cellClient(t *testing.T, g *gateway, cellID string) *http.Client {
	t.Helper()
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
	return g.client(&cert)
}

// The output reaches the results service with the cell of the certificate, the pod the run
// gate named, the length of the body and its declared digest; a new key answers 201.
func TestRunOutputCarriesTheCellOfTheCertificateAndThePodOfTheHeaders(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	g.results.created = true
	status, raw := g.putOutput(t, cellClient(t, g, "cell-0"), "/v1/cell/runs/"+runID+"/output", podHeaders(), "the output")
	if status != http.StatusCreated {
		t.Fatalf("status %d %s, want 201", status, raw)
	}
	var got cellapi.RunOutputRecorded
	if err := json.Unmarshal(raw, &got); err != nil || got.OutputID != "out-1" || got.Digest != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("answer %s (%v)", raw, err)
	}
	want := runresults.Producer{CellID: "cell-0", RunID: runID, JobUID: "job-1", PodUID: "pod-1"}
	if asked := g.results.asked(); len(asked) != 1 || asked[0] != want {
		t.Fatalf("the service was asked for %v, want %v", asked, want)
	}
	if g.results.bodies[0] != "the output" || g.results.declared[0] != "10 sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("the service got %q declared %q", g.results.bodies[0], g.results.declared[0])
	}
	g.results.created = false
	if status, raw := g.putOutput(t, cellClient(t, g, "cell-0"), "/v1/cell/runs/"+runID+"/output", podHeaders(), "the output"); status != http.StatusOK {
		t.Fatalf("a resend: status %d %s, want 200", status, raw)
	}
}

// The run of the path is the run the run gate named; a request that names another run, or
// no pod, never reaches the service.
func TestRunOutputRefusesHeadersThatDoNotNameThePathRunAndAPod(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c := cellClient(t, g, "cell-0")
	for name, edit := range map[string]func(h map[string]string){
		"another run": func(h map[string]string) { h[cellapi.HeaderRunID] = "6f1d2c3b-0000-4000-8000-000000000002" },
		"no run":      func(h map[string]string) { delete(h, cellapi.HeaderRunID) },
		"no Job":      func(h map[string]string) { delete(h, cellapi.HeaderJobUID) },
		"no pod":      func(h map[string]string) { delete(h, cellapi.HeaderPodUID) },
	} {
		h := podHeaders()
		edit(h)
		if status, raw := g.putOutput(t, c, "/v1/cell/runs/"+runID+"/output", h, "x"); status != http.StatusBadRequest {
			t.Errorf("%s: status %d %s, want 400", name, status, raw)
		}
	}
	if asked := g.results.asked(); len(asked) != 0 {
		t.Fatalf("the service was asked for %v", asked)
	}
}

// Each refusal of the service reaches the run entry as the code it acts on.
func TestRunOutputAnswersEachRefusalWithItsCode(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c := cellClient(t, g, "cell-0")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ports.ErrRunNotFound, http.StatusNotFound, cellapi.CodeRunNotFound},
		{runresults.ErrGrantRefused, http.StatusForbidden, cellapi.CodeOutputRefused},
		{runresults.ErrKeySealed, http.StatusForbidden, cellapi.CodeOutputRefused},
		{fmt.Errorf("another output: %w", ports.ErrRunIntegrity), http.StatusConflict, cellapi.CodeOutputConflict},
		{runresults.ErrOutputTooLarge, http.StatusRequestEntityTooLarge, cellapi.CodeOutputTooLarge},
		{runresults.ErrOutputMismatch, http.StatusUnprocessableEntity, cellapi.CodeOutputMismatch},
		{ports.ErrRunInvalidRequest, http.StatusBadRequest, cellapi.CodeInvalidRequest},
		{fmt.Errorf("%w: timeout", runresults.ErrStoreUnavailable), http.StatusServiceUnavailable, cellapi.CodeUnavailable},
		{errors.New("connection reset"), http.StatusServiceUnavailable, cellapi.CodeUnavailable},
	} {
		g.results.err = tc.err
		status, raw := g.putOutput(t, c, "/v1/cell/runs/"+runID+"/output", podHeaders(), "x")
		var e cellapi.ErrorResponse
		_ = json.Unmarshal(raw, &e)
		if status != tc.status || e.Code != tc.code {
			t.Errorf("%v: %d %q, want %d %q", tc.err, status, e.Code, tc.status, tc.code)
		}
	}
}

// The input streams with its length and digest, for the pod the run gate named.
func TestRunInputStreamsTheBytesWithTheirDigest(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	g.results.input = "the previous stage's output"
	req, err := http.NewRequest(http.MethodGet, g.url+"/v1/cell/runs/"+runID+"/input", nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range podHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := cellClient(t, g, "cell-0").Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != g.results.input || resp.ContentLength != int64(len(g.results.input)) ||
		resp.Header.Get(cellapi.HeaderInputDigest) != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("input: %d %q length %d digest %q", resp.StatusCode, body, resp.ContentLength, resp.Header.Get(cellapi.HeaderInputDigest))
	}
	g.results.err = runresults.ErrNoInput
	resp2, err := cellClient(t, g, "cell-0").Do(req.Clone(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var e cellapi.ErrorResponse
	_ = json.NewDecoder(resp2.Body).Decode(&e)
	if resp2.StatusCode != http.StatusNotFound || e.Code != cellapi.CodeNoInput {
		t.Fatalf("a first stage's input: %d %q, want 404 %q", resp2.StatusCode, e.Code, cellapi.CodeNoInput)
	}
}

