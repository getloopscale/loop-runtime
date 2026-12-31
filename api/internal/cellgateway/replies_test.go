// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

const (
	replyCommand = "6f0c4a52-3d4e-4b8f-9a51-0d6f2c1e9a10"
	replyClaim   = "0b6a2f8e-5c1d-4e7a-8f3b-2a9c6d4e1f20"
	replyDigest  = "ab0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
	replySession = "5d2e8f1a-3b4c-4d6e-9f0a-1b2c3d4e5f60"
)

// replyBodies are one valid request of each reply route.
var replyBodies = map[string]string{
	"/v1/cell/commands/" + replyCommand + "/acknowledge": `{"claim_id":"` + replyClaim + `","resource_uid":"uid-2","generation":3,"snapshot_digest":"` + replyDigest + `"}`,
	"/v1/cell/commands/" + replyCommand + "/defer":       `{"claim_id":"` + replyClaim + `","retry_after_seconds":30,"reason":"cell busy"}`,
	"/v1/cell/commands/" + replyCommand + "/fail":        `{"claim_id":"` + replyClaim + `","reason":"bad manifest"}`,
	"/v1/cell/commands/" + replyCommand + "/retired":     `{"claim_id":"` + replyClaim + `"}`,
	"/v1/cell/statuses":    `{"environment_uid":"` + replyCommand + `","session_id":"` + replySession + `","report_seq":2,"version":7,"resource_uid":"uid-2","placement_epoch":1,"revision":4,"generation":3,"observed_generation":3,"ready":true,"snapshot_digest":"` + replyDigest + `","components":[{"name":"web","role":"server-direct","epoch":1,"revision":4,"generation":3,"state":"Ready","reason":"Available"}]}`,
	"/v1/cell/observation": `{"session_id":"` + replySession + `","report_seq":2}`,
}

func decodeAnswer(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("answer %s: %v", raw, err)
	}
	return out
}

// Each reply acts under the cell of the certificate, the command of the path and the
// fields of the body, and answers with its outcome.
func TestGatewayRepliesActAsTheCellOfTheCertificate(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-1": "active"})
	cell1, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-1"))
	claim := ports.DeliveryClaim{CellID: "cell-1", CommandID: replyCommand, ClaimID: replyClaim}
	want := map[string]struct {
		outcome string
		call    any
	}{
		"/v1/cell/commands/" + replyCommand + "/acknowledge": {"acknowledged", ports.DeliveryAck{Claim: claim, ResourceUID: "uid-2", Generation: 3, SnapshotDigest: replyDigest}},
		"/v1/cell/commands/" + replyCommand + "/defer":       {"deferred", deferCall{claim, 30 * time.Second, "cell busy"}},
		"/v1/cell/commands/" + replyCommand + "/fail":        {"failed", failCall{claim, "bad manifest"}},
		"/v1/cell/commands/" + replyCommand + "/retired":     {"acknowledged", retiredCall{claim}},
		"/v1/cell/statuses": {"accepted", ports.DeliveryStatus{
			CellID: "cell-1", EnvironmentUID: replyCommand, Version: 7, ResourceUID: "uid-2", PlacementEpoch: 1,
			Revision: 4, Generation: 3, ObservedGeneration: 3, Ready: true, SnapshotDigest: replyDigest,
			SessionID: replySession, ReportSeq: 2,
			Components: []ports.DeliveryComponent{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 4, Generation: 3, State: "Ready", Reason: "Available"}},
		}},
		"/v1/cell/observation": {"taken", ports.CellReport{CellID: "cell-1", SessionID: replySession, ReportSeq: 2}},
	}
	for path, body := range replyBodies {
		before := len(g.outbox.recorded())
		status, raw, err := g.post(t, g.client(&cell1), path, body)
		if err != nil || status != http.StatusOK {
			t.Fatalf("%s: %d %s, %v", path, status, raw, err)
		}
		if got := decodeAnswer(t, raw)["outcome"]; got != want[path].outcome {
			t.Errorf("%s: outcome %q, want %q", path, got, want[path].outcome)
		}
		calls := g.outbox.recorded()
		if len(calls) != before+1 || !reflect.DeepEqual(calls[before], want[path].call) {
			t.Errorf("%s: the outbox was asked %+v, want %+v", path, calls[before:], want[path].call)
		}
		// A body cannot name the cell: the field is unknown and the request is refused.
		named := strings.Replace(body, "{", `{"cell_id":"cell-0",`, 1)
		if status, raw, err := g.post(t, g.client(&cell1), path, named); err != nil || status != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
			t.Errorf("%s naming cell-0 in the body: %d %s, %v, want 400 invalid_request", path, status, raw, err)
		}
	}
	if got := g.outbox.recorded(); len(got) != len(replyBodies) {
		t.Fatalf("the outbox acted %d times, want %d", len(got), len(replyBodies))
	}
}

// Each refusal of the outbox reaches the agent as the code it acts on; a failure of the
// outbox is unavailable and says nothing of the cause.
func TestGatewayAnswersEachRefusalOfTheOutboxWithItsCode(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{ports.ErrDeliveryInvalidRequest, http.StatusBadRequest, "invalid_request"},
		{ports.ErrDeliveryClaimNotCurrent, http.StatusConflict, "claim_not_current"},
		{ports.ErrDeliveryDigestDiverged, http.StatusConflict, "digest_diverged"},
		{ports.ErrDeliveryUIDRetired, http.StatusConflict, "uid_retired"},
		{ports.ErrDeliveryOperationNotSupported, http.StatusConflict, "operation_not_supported"},
		{ports.ErrDeliveryStatusStale, http.StatusConflict, "status_stale"},
		{errors.New("pool closed: secret-host:5432"), http.StatusServiceUnavailable, "unavailable"},
	} {
		g.outbox.refuseWith(fmt.Errorf("delivery outbox: wrapped: %w", c.err))
		for path, body := range replyBodies {
			status, raw, err := g.post(t, g.client(&cell0), path, body)
			if err != nil || status != c.status {
				t.Errorf("%s refused with %v: %d %s, %v, want %d", path, c.err, status, raw, err, c.status)
				continue
			}
			if got := decodeAnswer(t, raw)["code"]; got != c.code {
				t.Errorf("%s refused with %v: code %q, want %q", path, c.err, got, c.code)
			}
			if c.code == "unavailable" && strings.Contains(string(raw), "secret-host") {
				t.Errorf("%s: the answer %s carries the outbox's error", path, raw)
			}
		}
	}
}

// A status the outbox already held is answered unchanged, so the agent can tell it from
// one that moved the version.
func TestGatewayAnswersUnchangedForAStatusTheOutboxHeld(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	g.outbox.unchanged = true
	status, raw, err := g.post(t, g.client(&cell0), "/v1/cell/statuses", replyBodies["/v1/cell/statuses"])
	if err != nil || status != http.StatusOK || decodeAnswer(t, raw)["outcome"] != "unchanged" {
		t.Fatalf("a status the outbox held: %d %s, %v, want 200 unchanged", status, raw, err)
	}
}

// The status versions, and the outcomes of the candidates named, are read for the cell of
// the certificate, in the order asked, and at most MaxVersionsBatch at a time. A request
// without one candidate per environment reaches nothing.
func TestGatewayReadsStatusVersionsOfTheCellOfTheCertificate(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-1": "active"})
	cell1, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-1"))
	status, raw, err := g.post(t, g.client(&cell1), "/v1/cell/statuses/versions",
		`{"environment_uids":["a","b","c"],"candidates":[{"placement_epoch":1,"revision":1},{"placement_epoch":2,"revision":7},{"placement_epoch":0,"revision":0}]}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("versions: %d %s, %v", status, raw, err)
	}
	var got cellapi.StatusVersionsResponse
	if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got.Versions, []int64{1, 2, 3}) {
		t.Fatalf("versions answer %s (%v), want [1 2 3]", raw, err)
	}
	wantOutcomes := []cellapi.CandidateOutcome{{Outcome: cellapi.CandidateInFlight}, {Outcome: cellapi.CandidateSucceeded, ActiveRevision: 7}, {Outcome: cellapi.CandidateNone}}
	if !reflect.DeepEqual(got.Outcomes, wantOutcomes) {
		t.Fatalf("outcomes answer %s, want %+v", raw, wantOutcomes)
	}
	wantCalls := []any{
		versionsCall{"cell-1", []string{"a", "b", "c"}},
		outcomesCall{"cell-1", []ports.DeliveryCandidate{{EnvironmentUID: "a", PlacementEpoch: 1, Revision: 1}, {EnvironmentUID: "b", PlacementEpoch: 2, Revision: 7}, {EnvironmentUID: "c"}}},
	}
	if calls := g.outbox.recorded(); !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("the outbox was asked %+v, want %+v", calls, wantCalls)
	}
	uids := make([]string, cellapi.MaxVersionsBatch+1)
	for i := range uids {
		uids[i] = fmt.Sprintf("%d", i)
	}
	body, _ := json.Marshal(cellapi.StatusVersionsRequest{EnvironmentUIDs: uids, Candidates: make([]cellapi.CandidateRef, len(uids))})
	for _, tc := range []struct{ name, body string }{
		{fmt.Sprintf("%d environments", len(uids)), string(body)},
		{"no candidates", `{"environment_uids":["a"]}`},
		{"null candidates", `{"environment_uids":["a"],"candidates":null}`},
		{"one candidate for two environments", `{"environment_uids":["a","b"],"candidates":[{"placement_epoch":1,"revision":2}]}`},
	} {
		if status, raw, err := g.post(t, g.client(&cell1), "/v1/cell/statuses/versions", tc.body); err != nil || status != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
			t.Fatalf("%s: %d %s, %v, want 400 invalid_request", tc.name, status, raw, err)
		}
	}
	if calls := g.outbox.recorded(); len(calls) != len(wantCalls) {
		t.Fatalf("a refused request reached the outbox: %+v", calls[len(wantCalls):])
	}
	g.outbox.refuseWith(ports.ErrDeliveryInvalidRequest)
	if status, raw, err := g.post(t, g.client(&cell1), "/v1/cell/statuses/versions", `{"environment_uids":["x"],"candidates":[{"placement_epoch":1,"revision":1}]}`); err != nil || status != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
		t.Fatalf("a refusal of the outbox: %d %s, %v, want 400 invalid_request", status, raw, err)
	}
}

// A reply is one object of known fields; a deferral waits 0 to MaxRetryAfter, and a
// deferral or failure says why in at most 1024 bytes. None of these reaches the outbox.
func TestGatewayRefusesAMalformedReply(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	cmd := "/v1/cell/commands/" + replyCommand
	maxSeconds := int64(cellapi.MaxRetryAfter / time.Second)
	cases := map[string][2]string{
		"empty acknowledgement":     {cmd + "/acknowledge", ``},
		"two acknowledgements":      {cmd + "/acknowledge", replyBodies[cmd+"/acknowledge"] + replyBodies[cmd+"/acknowledge"]},
		"acknowledgement and junk":  {cmd + "/acknowledge", replyBodies[cmd+"/acknowledge"] + "x"},
		"generation as a string":    {cmd + "/acknowledge", `{"claim_id":"` + replyClaim + `","generation":"3"}`},
		"negative delay":            {cmd + "/defer", `{"claim_id":"` + replyClaim + `","retry_after_seconds":-1,"reason":"r"}`},
		"delay above the bound":     {cmd + "/defer", fmt.Sprintf(`{"claim_id":"%s","retry_after_seconds":%d,"reason":"r"}`, replyClaim, maxSeconds+1)},
		"delay that overflows":      {cmd + "/defer", fmt.Sprintf(`{"claim_id":"%s","retry_after_seconds":%d,"reason":"r"}`, replyClaim, int64(1)<<62)},
		"deferral without a reason": {cmd + "/defer", `{"claim_id":"` + replyClaim + `","retry_after_seconds":1}`},
		"deferral with a long one":  {cmd + "/defer", `{"claim_id":"` + replyClaim + `","retry_after_seconds":1,"reason":"` + strings.Repeat("r", 1025) + `"}`},
		"failure without a reason":  {cmd + "/fail", `{"claim_id":"` + replyClaim + `"}`},
		"failure with a long one":   {cmd + "/fail", `{"claim_id":"` + replyClaim + `","reason":"` + strings.Repeat("r", 1025) + `"}`},
		"status of unknown fields":  {"/v1/cell/statuses", `{"environment_uid":"e","state":"ready"}`},
		"body above the size bound": {cmd + "/fail", `{"claim_id":"` + replyClaim + `","reason":"` + strings.Repeat("r", 5000) + `"}`},
		"status and another":        {"/v1/cell/statuses", replyBodies["/v1/cell/statuses"] + "{}"},
		"version as a fraction":     {"/v1/cell/statuses", `{"version":1.5}`},
		"retry delay as a fraction": {cmd + "/defer", `{"claim_id":"` + replyClaim + `","retry_after_seconds":0.5,"reason":"r"}`},
		"empty retirement":          {cmd + "/retired", ``},
		"retirement with a reason":  {cmd + "/retired", `{"claim_id":"` + replyClaim + `","reason":"r"}`},
		"two retirements":           {cmd + "/retired", replyBodies[cmd+"/retired"] + replyBodies[cmd+"/retired"]},
	}
	for name, c := range cases {
		status, raw, err := g.post(t, g.client(&cell0), c[0], c[1])
		if err != nil || status != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
			t.Errorf("%s: %d %s, %v, want 400 invalid_request", name, status, raw, err)
		}
	}
	for name, body := range map[string]string{
		"no delay":           `{"claim_id":"` + replyClaim + `","retry_after_seconds":0,"reason":"r"}`,
		"the longest delay":  fmt.Sprintf(`{"claim_id":"%s","retry_after_seconds":%d,"reason":"r"}`, replyClaim, maxSeconds),
		"the longest reason": `{"claim_id":"` + replyClaim + `","retry_after_seconds":1,"reason":"` + strings.Repeat("r", 1024) + `"}`,
	} {
		if status, raw, err := g.post(t, g.client(&cell0), cmd+"/defer", body); err != nil || status != http.StatusOK {
			t.Errorf("%s: %d %s, %v, want 200", name, status, raw, err)
		}
	}
	if got := g.outbox.recorded(); len(got) != 3 {
		t.Fatalf("the outbox acted on %d replies, want the 3 valid deferrals: %+v", len(got), got)
	}
}

// A reply from a cell the registry does not admit never reaches the outbox.
func TestGatewayAdmitsRepliesOnlyFromAnAdmittedCell(t *testing.T) {
	g := startGateway(t, registry{"cell-retired": "retired"})
	for _, cellID := range []string{"cell-retired", "cell-unknown"} {
		cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
		for path, body := range replyBodies {
			if status, raw, err := g.post(t, g.client(&cert), path, body); err != nil || status != http.StatusForbidden || decodeAnswer(t, raw)["code"] != "forbidden" {
				t.Errorf("%s %s: %d %s, %v, want 403 forbidden", cellID, path, status, raw, err)
			}
		}
	}
	if got := g.outbox.recorded(); len(got) != 0 {
		t.Fatalf("the outbox acted on %+v", got)
	}
}

// A body is at most 4 KiB: a valid failure padded with spaces to 4096 bytes is served, the
// same padded to 4097 bytes is refused before it reaches the outbox.
func TestGatewayBoundsTheBodyOfAReply(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	body := replyBodies["/v1/cell/commands/"+replyCommand+"/fail"]
	padded := func(n int) string { return body + strings.Repeat(" ", n-len(body)) }
	path := "/v1/cell/commands/" + replyCommand + "/fail"
	if status, raw, err := g.post(t, g.client(&cell0), path, padded(4096)); err != nil || status != http.StatusOK {
		t.Fatalf("4096 bytes: %d %s, %v, want 200", status, raw, err)
	}
	if status, raw, err := g.post(t, g.client(&cell0), path, padded(4097)); err != nil || status != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
		t.Fatalf("4097 bytes: %d %s, %v, want 400 invalid_request", status, raw, err)
	}
	// A status has room for its components: its own bound, 32 KiB.
	status := replyBodies["/v1/cell/statuses"]
	pad := func(n int) string { return status + strings.Repeat(" ", n-len(status)) }
	if code, raw, err := g.post(t, g.client(&cell0), "/v1/cell/statuses", pad(32<<10)); err != nil || code != http.StatusOK {
		t.Fatalf("status of 32 KiB: %d %s, %v, want 200", code, raw, err)
	}
	if code, raw, err := g.post(t, g.client(&cell0), "/v1/cell/statuses", pad(32<<10+1)); err != nil || code != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
		t.Fatalf("status of 32 KiB and 1 byte: %d %s, %v, want 400 invalid_request", code, raw, err)
	}
	// The status already holds one component: MaxComponents in all are taken, and one
	// more is refused though it fits in the bytes.
	component := `{"name":"c%d","role":"r","epoch":1,"revision":1,"generation":1,"state":"Ready","reason":"A"}`
	withComponents := func(total int) string {
		var more []string
		for i := range total - 1 {
			more = append(more, fmt.Sprintf(component, i))
		}
		return strings.Replace(status, `"components":[`, `"components":[`+strings.Join(more, ",")+`,`, 1)
	}
	if code, raw, err := g.post(t, g.client(&cell0), "/v1/cell/statuses", withComponents(cellapi.MaxComponents)); err != nil || code != http.StatusOK {
		t.Fatalf("status of %d components: %d %s, %v, want 200", cellapi.MaxComponents, code, raw, err)
	}
	if code, raw, err := g.post(t, g.client(&cell0), "/v1/cell/statuses", withComponents(cellapi.MaxComponents+1)); err != nil || code != http.StatusBadRequest || decodeAnswer(t, raw)["code"] != "invalid_request" {
		t.Fatalf("status of %d components: %d %s, %v, want 400 invalid_request", cellapi.MaxComponents+1, code, raw, err)
	}
	if got := g.outbox.recorded(); len(got) != 3 {
		t.Fatalf("the outbox acted on %d replies, want the three within their bounds", len(got))
	}
}
