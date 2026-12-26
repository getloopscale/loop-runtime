// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// cellAPIClient is the agent's client of the gateway, with the cell's credentials in
// files as the agent reads them.
func (gw *cellGatewayOn) cellAPIClient(t *testing.T, cellID string) *cellapi.Client {
	t.Helper()
	_, certPEM, keyPEM := gw.cellCA.Issue(t, cellapitest.CellLeaf("cells.test", cellID))
	dir := t.TempDir()
	creds := &cellapi.FileCredentials{
		CertFile:     cellapitest.WriteFile(t, dir, "tls.crt", certPEM),
		KeyFile:      cellapitest.WriteFile(t, dir, "tls.key", keyPEM),
		ServerCAFile: cellapitest.WriteFile(t, dir, "ca.crt", gw.serverCAPEM),
	}
	if err := creds.Load(); err != nil {
		t.Fatal(err)
	}
	c, err := cellapi.NewClient(cellapi.ClientConfig{BaseURL: gw.url, Transport: creds, Timeout: 30 * time.Second, MaxClaimBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The agent's client against the gateway as the API serves it, over mutual TLS and the
// outbox in PostgreSQL: every route of the contract, read by the gateway and answered
// back, with the code the agent acts on. Both sides use the types of pkg/cellapi; the
// literal bodies of the gateway's own tests pin the wire form.
func TestCellAPIClientSpeaksTheGatewayContract(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	envs := map[string]ports.DeliveryEnvironment{}
	for _, name := range []string{"client-ack", "client-defer", "client-fail"} {
		env := f.environment(t, doutTenant, name, "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), name))
		envs[env.UID] = env
	}
	gw := startCellGatewayOn(t, f)
	client := gw.cellAPIClient(t, "cell-0")
	ctx := context.Background()

	claimed, err := client.Claim(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 3 {
		t.Fatalf("claimed %d commands, want 3", len(claimed))
	}
	byName := map[string]cellapi.Command{}
	for _, c := range claimed {
		env, ok := envs[c.EnvironmentUID]
		sum := sha256.Sum256(c.Snapshot)
		if !ok || c.Kind != cellapi.CommandApply || c.TenantID != doutTenant || c.ClaimID == "" ||
			c.PlacementEpoch != env.PlacementEpoch || c.Revision < 1 || hex.EncodeToString(sum[:]) != c.SnapshotDigest {
			t.Fatalf("claimed %+v, want an apply command of one of the three environments with its snapshot's digest", c)
		}
		byName[env.Environment] = c
	}
	ack, deferred, failed := byName["client-ack"], byName["client-defer"], byName["client-fail"]

	reply := cellapi.Acknowledgement{ClaimID: ack.ClaimID, ResourceUID: "uid-a", Generation: 1, SnapshotDigest: ack.SnapshotDigest}
	if err := client.Acknowledge(ctx, ack.ID, reply); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	// The same reply after its answer was lost.
	if err := client.Acknowledge(ctx, ack.ID, reply); err != nil {
		t.Fatalf("acknowledge again: %v", err)
	}
	// The candidate of client-ack is its revision, still in flight; the one named for
	// client-defer carries an epoch the revision was not delivered under.
	versions, outcomes, err := client.StatusVersions(ctx, []string{ack.EnvironmentUID, deferred.EnvironmentUID},
		[]cellapi.CandidateRef{{PlacementEpoch: ack.PlacementEpoch, Revision: ack.Revision}, {PlacementEpoch: deferred.PlacementEpoch + 1, Revision: deferred.Revision}})
	if err != nil || len(versions) != 2 || versions[0] != 1 || versions[1] != 0 {
		t.Fatalf("status versions = %v, %v, want [1 0]", versions, err)
	}
	if want := []cellapi.CandidateOutcome{{Outcome: cellapi.CandidateInFlight}, {Outcome: cellapi.CandidateSuperseded}}; !slices.Equal(outcomes, want) {
		t.Fatalf("candidate outcomes = %+v, want %+v", outcomes, want)
	}
	session := uuid.NewString()
	if outcome, err := client.Observe(ctx, cellapi.Observation{SessionID: session, ReportSeq: 1}); err != nil || outcome != cellapi.OutcomeOpened {
		t.Fatalf("open report 1: %s, %v; want opened", outcome, err)
	}
	status := cellapi.Status{
		EnvironmentUID: ack.EnvironmentUID, Version: versions[0], ResourceUID: "uid-a", PlacementEpoch: ack.PlacementEpoch,
		Revision: ack.Revision, Generation: 1, ObservedGeneration: 1, Ready: true, SnapshotDigest: ack.SnapshotDigest,
		SessionID: session, ReportSeq: 1,
		Components: []cellapi.Component{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: 1, State: "Ready", Reason: "Available"}},
	}
	if changed, err := client.ReportStatus(ctx, status); err != nil || !changed {
		t.Fatalf("report a status: %v, %v", changed, err)
	}
	if _, err := client.ReportStatus(ctx, status); cellapi.CodeOf(err) != cellapi.CodeStatusStale {
		t.Fatalf("the same status at the old version: %v, want %s", err, cellapi.CodeStatusStale)
	}
	// The deadline of the operation in flight counted report 1; the next report says the
	// environment could not be observed, and it is undecidable.
	deadlines := func() ports.DeliveryDeadline {
		t.Helper()
		d, err := f.outbox.DeliveryDeadlines(asTenant(doutTenant), ack.EnvironmentUID)
		if err != nil {
			t.Fatalf("deadlines of %s: %v", ack.EnvironmentUID, err)
		}
		return d.Progress
	}
	if p := deadlines(); !p.Decidable || p.LastCountedReportSeq != 1 {
		t.Fatalf("progress after report 1 = %+v, want decidable with report 1 counted", p)
	}
	if outcome, err := client.Observe(ctx, cellapi.Observation{SessionID: session, ReportSeq: 2}); err != nil || outcome != cellapi.OutcomeTaken {
		t.Fatalf("open report 2: %s, %v; want taken", outcome, err)
	}
	if _, err := client.ReportStatus(ctx, cellapi.Status{EnvironmentUID: ack.EnvironmentUID, SessionID: session, ReportSeq: 2,
		UnavailableReason: cellapi.UnavailableReadFailed}); err != nil {
		t.Fatalf("report the environment unobservable in report 2: %v", err)
	}
	if p := deadlines(); p.Decidable {
		t.Fatalf("progress after report 2 said the environment could not be observed = %+v, want undecidable", p)
	}

	if err := client.Defer(ctx, deferred.ID, cellapi.Deferral{ClaimID: deferred.ClaimID, RetryAfterSeconds: 30, Reason: "cell busy"}); err != nil {
		t.Fatalf("defer: %v", err)
	}
	if got := cellapi.CodeOf(client.Acknowledge(ctx, deferred.ID, cellapi.Acknowledgement{
		ClaimID: deferred.ClaimID, ResourceUID: "uid-d", Generation: 1, SnapshotDigest: deferred.SnapshotDigest,
	})); got != cellapi.CodeClaimNotCurrent {
		t.Fatalf("acknowledge a deferred command: code %q, want %s", got, cellapi.CodeClaimNotCurrent)
	}
	if got := cellapi.CodeOf(client.Fail(ctx, failed.ID, cellapi.Failure{ClaimID: "not-a-claim", Reason: "bad manifest"})); got != cellapi.CodeInvalidRequest {
		t.Fatalf("fail under a malformed claim: code %q, want %s", got, cellapi.CodeInvalidRequest)
	}
	if err := client.Fail(ctx, failed.ID, cellapi.Failure{ClaimID: failed.ClaimID, Reason: "bad manifest"}); err != nil {
		t.Fatalf("fail: %v", err)
	}

	var states []string
	for _, c := range []cellapi.Command{ack, deferred, failed} {
		got := f.commandState(t, envs[c.EnvironmentUID], c.ID)
		states = append(states, string(got.State)+" "+got.LastError)
	}
	sort.Strings(states)
	want := []string{"acknowledged ", "failed bad manifest", "pending cell busy"}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("commands are %q, want %q", states, want)
		}
	}
	if st := f.cellState(t, envs[ack.EnvironmentUID]); st.AckedResourceUID != "uid-a" || st.StatusVersion != 2 || st.Status == nil {
		t.Fatalf("cell state = %+v, want uid-a acknowledged and its status accepted at version 2", st)
	}

	gw.stop(t)
	if _, err := client.Claim(ctx, 8); !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("claim from a stopped gateway: %v, want ErrUnavailable", err)
	}
}
