// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type gatewayCommand struct {
	ID             string `json:"id"`
	ClaimID        string `json:"claim_id"`
	EnvironmentUID string `json:"environment_uid"`
	PlacementEpoch int64  `json:"placement_epoch"`
	Revision       int64  `json:"revision"`
	Kind           string `json:"kind"`
	SnapshotDigest string `json:"snapshot_digest"`
}

type gatewayAnswer struct {
	Outcome string `json:"outcome"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// claimOne claims through the gateway as the cell and returns its one command.
func (gw *cellGatewayOn) claimOne(t *testing.T, cellID string) gatewayCommand {
	t.Helper()
	var got struct {
		Commands []gatewayCommand `json:"commands"`
	}
	if status := gw.post(t, cellID, "/v1/cell/commands/claim", map[string]int{"batch": 8}, &got); status != http.StatusOK || len(got.Commands) != 1 {
		t.Fatalf("%s claimed %d %+v, want one command", cellID, status, got)
	}
	return got.Commands[0]
}

// reply sends a reply as the cell and checks the answer's status and outcome or code.
func (gw *cellGatewayOn) reply(t *testing.T, cellID, path string, body any, wantStatus int, want string) {
	t.Helper()
	var got gatewayAnswer
	status := gw.post(t, cellID, path, body, &got)
	if status != wantStatus || (got.Outcome != want && got.Code != want) {
		t.Fatalf("%s %s: %d %+v, want %d %s", cellID, path, status, got, wantStatus, want)
	}
}

func gatewayAck(c gatewayCommand, uid string) map[string]any {
	return map[string]any{"claim_id": c.ClaimID, "resource_uid": uid, "record_uid": testRecord, "generation": 1, "snapshot_digest": c.SnapshotDigest}
}

func gatewayStatus(c gatewayCommand, uid string, seq int64) map[string]any {
	return map[string]any{
		"environment_uid": c.EnvironmentUID, "resource_uid": uid, "record_uid": testRecord, "seq": seq, "placement_epoch": c.PlacementEpoch,
		"revision": c.Revision, "generation": 1, "observed_generation": 1, "ready": true, "snapshot_digest": c.SnapshotDigest,
	}
}

// AckAttempt's Lose and Accept and StatusBinding's Receive and RequestRebind through the
// gateway, as the API serves them: a reply acts as the cell of the certificate, an
// acknowledgement whose answer was lost is accepted again, a status binds nothing before
// the first acknowledgement, a status of a new record is answered pair_not_bound and
// issues a rebind the cell claims and acknowledges, and a cell cannot act on another
// cell's command or report another cell's environment.
func TestCellGatewayRepliesActOnlyOnTheCellsOwnCommands(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "gateway-replies", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	gw := startCellGatewayOn(t, f, "cell-0", "cell-1")
	cmd := gw.claimOne(t, "cell-0")
	ackPath := "/v1/cell/commands/" + cmd.ID + "/acknowledge"

	gw.reply(t, "cell-0", "/v1/cell/statuses", gatewayStatus(cmd, "uid-a", 1), http.StatusConflict, "pair_not_bound")
	gw.reply(t, "cell-1", ackPath, gatewayAck(cmd, "uid-a"), http.StatusConflict, "claim_not_current")
	gw.reply(t, "cell-1", "/v1/cell/commands/"+cmd.ID+"/fail", map[string]any{"claim_id": cmd.ClaimID, "reason": "not mine"}, http.StatusConflict, "claim_not_current")
	if got := f.commandState(t, env, cmd.ID); got.State != ports.DeliveryCommandPending || got.LastError != "" {
		t.Fatalf("after cell-1's replies the command is %s %q, want pending and untouched", got.State, got.LastError)
	}

	gw.reply(t, "cell-0", ackPath, gatewayAck(cmd, "uid-a"), http.StatusOK, "acknowledged")
	gw.reply(t, "cell-0", ackPath, gatewayAck(cmd, "uid-a"), http.StatusOK, "acknowledged")
	// Another reply to the acknowledged command is not the attempt's reply.
	gw.reply(t, "cell-0", ackPath, gatewayAck(cmd, "uid-b"), http.StatusConflict, "claim_not_current")
	if st := f.cellState(t, env); st.CellID != "cell-0" || st.BoundUID != "uid-a" || st.AckedRevision != cmd.Revision {
		t.Fatalf("cell state = %+v, want cell-0 bound to uid-a at revision %d", st, cmd.Revision)
	}

	gw.reply(t, "cell-0", "/v1/cell/statuses", gatewayStatus(cmd, "uid-a", 1), http.StatusOK, "accepted")
	gw.reply(t, "cell-0", "/v1/cell/statuses", gatewayStatus(cmd, "uid-a", 1), http.StatusConflict, "status_stale")
	gw.reply(t, "cell-1", "/v1/cell/statuses", gatewayStatus(cmd, "uid-a", 2), http.StatusConflict, "pair_not_bound")
	if st := f.cellState(t, env); st.AcceptedSeq != 1 || st.Status == nil || st.Status.CellID != "cell-0" {
		t.Fatalf("cell state = %+v, want cell-0's status 1 only", st)
	}

	renewed := gatewayStatus(cmd, "uid-a", 1)
	renewed["record_uid"] = "rec-2"
	gw.reply(t, "cell-0", "/v1/cell/statuses", renewed, http.StatusConflict, "pair_not_bound")
	if got := f.claim(t, "cell-1"); len(got) != 0 {
		t.Fatalf("cell-1 claimed %+v, want nothing of cell-0's", got)
	}
	rebind := gw.claimOne(t, "cell-0")
	if rebind.Kind != "rebind" || rebind.Revision != cmd.Revision {
		t.Fatalf("claimed %+v, want the rebind of revision %d", rebind, cmd.Revision)
	}
	rebindAck := gatewayAck(rebind, "uid-a")
	rebindAck["record_uid"] = "rec-2"
	gw.reply(t, "cell-1", "/v1/cell/commands/"+rebind.ID+"/acknowledge", rebindAck, http.StatusConflict, "claim_not_current")
	gw.reply(t, "cell-0", "/v1/cell/commands/"+rebind.ID+"/acknowledge", rebindAck, http.StatusOK, "acknowledged")
	gw.reply(t, "cell-0", "/v1/cell/statuses", renewed, http.StatusOK, "accepted")
	gw.reply(t, "cell-0", "/v1/cell/commands/not-a-command/acknowledge", gatewayAck(cmd, "uid-a"), http.StatusBadRequest, "invalid_request")
	gw.stop(t)
}

// A deferral gives the command back with its reason, to be claimed again; a failure ends
// it with its reason, and a second failure under the same claim is not current.
func TestCellGatewayDefersAndFailsUnderTheCurrentClaim(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "gateway-defer", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	gw := startCellGatewayOn(t, f, "cell-0")
	cmd := gw.claimOne(t, "cell-0")
	path := "/v1/cell/commands/" + cmd.ID

	gw.reply(t, "cell-0", path+"/defer", map[string]any{"claim_id": cmd.ClaimID, "retry_after_seconds": 0, "reason": "cell busy"}, http.StatusOK, "deferred")
	if got := f.commandState(t, env, cmd.ID); got.State != ports.DeliveryCommandPending || got.LastError != "cell busy" {
		t.Fatalf("after the deferral the command is %s %q, want pending with its reason", got.State, got.LastError)
	}
	gw.reply(t, "cell-0", path+"/defer", map[string]any{"claim_id": cmd.ClaimID, "retry_after_seconds": 0, "reason": "again"}, http.StatusConflict, "claim_not_current")

	again := gw.claimOne(t, "cell-0")
	if again.ID != cmd.ID || again.ClaimID == cmd.ClaimID {
		t.Fatalf("claimed again %+v, want command %s under a new claim", again, cmd.ID)
	}
	gw.reply(t, "cell-0", path+"/fail", map[string]any{"claim_id": again.ClaimID, "reason": "bad manifest"}, http.StatusOK, "failed")
	if got := f.commandState(t, env, cmd.ID); got.State != ports.DeliveryCommandFailed || got.LastError != "bad manifest" {
		t.Fatalf("after the failure the command is %s %q, want failed with its reason", got.State, got.LastError)
	}
	gw.reply(t, "cell-0", path+"/fail", map[string]any{"claim_id": again.ClaimID, "reason": "bad manifest"}, http.StatusConflict, "claim_not_current")
	gw.stop(t)
}

// PostgreSQL text holds no NUL character: a reply that carries one is malformed, and
// sending it again cannot succeed, so the gateway answers invalid_request and not
// unavailable, names the field, and nothing changes.
func TestCellGatewayRefusesTextTheDatabaseCannotHold(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "gateway-nul", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	gw := startCellGatewayOn(t, f, "cell-0")
	cmd := gw.claimOne(t, "cell-0")
	path := "/v1/cell/commands/" + cmd.ID
	record := gatewayAck(cmd, "uid-b")
	record["record_uid"] = "rec\x00a"
	recordStatus := gatewayStatus(cmd, "uid-b", 1)
	recordStatus["record_uid"] = "rec\x00a"
	for name, c := range map[string]struct {
		path string
		body any
	}{
		"failure reason":      {path + "/fail", map[string]any{"claim_id": cmd.ClaimID, "reason": "bad\x00manifest"}},
		"deferral reason":     {path + "/defer", map[string]any{"claim_id": cmd.ClaimID, "retry_after_seconds": 0, "reason": "busy\x00"}},
		"acknowledged UID":    {path + "/acknowledge", gatewayAck(cmd, "uid\x00a")},
		"acknowledged record": {path + "/acknowledge", record},
		"status resource UID": {"/v1/cell/statuses", gatewayStatus(cmd, "uid\x00a", 1)},
		"status record UID":   {"/v1/cell/statuses", recordStatus},
	} {
		var got gatewayAnswer
		if status := gw.post(t, "cell-0", c.path, c.body, &got); status != http.StatusBadRequest || got.Code != "invalid_request" || !strings.Contains(got.Error, "holds a NUL character") {
			t.Errorf("%s with a NUL: %d %+v, want 400 invalid_request naming the NUL", name, status, got)
		}
	}
	if got := f.commandState(t, env, cmd.ID); got.State != ports.DeliveryCommandPending || got.LastError != "" {
		t.Fatalf("after the refusals the command is %s %q, want pending and untouched", got.State, got.LastError)
	}
	gw.stop(t)
}
