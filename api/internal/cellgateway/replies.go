// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// maxBodyBytes bounds every request body of the cell API.
const maxBodyBytes = 4 << 10

// The codes of the cell API's answers. The agent acts on the code, never on the message:
//
//   - invalid_request: the request is malformed; sending it again cannot succeed.
//   - unavailable: the outcome is unknown (the outbox may have acted before it failed);
//     the agent sends the same request again, which every route makes safe.
//   - claim_not_current: the claim expired or was replaced; the agent drops the command,
//     which comes back in a later claim if it is still due.
//   - digest_diverged, uid_not_bound, uid_retired, operation_not_supported: the outbox
//     refused the acknowledgement for good; the command stays as the outbox left it.
//   - status_stale: the status will never be accepted; the agent drops it.
//   - status_ahead_of_ack: the acknowledgement of the status's key can still come; the
//     agent keeps the status and reports it again after the acknowledgement.
const (
	codeInvalidRequest        = "invalid_request"
	codeUnauthenticated       = "unauthenticated"
	codeForbidden             = "forbidden"
	codeUnavailable           = "unavailable"
	codeClaimNotCurrent       = "claim_not_current"
	codeDigestDiverged        = "digest_diverged"
	codeUIDNotBound           = "uid_not_bound"
	codeUIDRetired            = "uid_retired"
	codeOperationNotSupported = "operation_not_supported"
	codeStatusStale           = "status_stale"
	codeStatusAheadOfAck      = "status_ahead_of_ack"
)

// outboxRefusals maps each refusal of the outbox to the answer the agent acts on. Any
// other error is the outbox failing, and the agent sends the same request again.
var outboxRefusals = []struct {
	err    error
	status int
	code   string
}{
	{ports.ErrDeliveryInvalidRequest, http.StatusBadRequest, codeInvalidRequest},
	{ports.ErrDeliveryClaimNotCurrent, http.StatusConflict, codeClaimNotCurrent},
	{ports.ErrDeliveryDigestDiverged, http.StatusConflict, codeDigestDiverged},
	{ports.ErrDeliveryUIDNotBound, http.StatusConflict, codeUIDNotBound},
	{ports.ErrDeliveryUIDRetired, http.StatusConflict, codeUIDRetired},
	{ports.ErrDeliveryOperationNotSupported, http.StatusConflict, codeOperationNotSupported},
	{ports.ErrDeliveryStatusStale, http.StatusConflict, codeStatusStale},
	{ports.ErrDeliveryStatusAheadOfAck, http.StatusConflict, codeStatusAheadOfAck},
}

type outcomeResponse struct {
	Outcome string `json:"outcome"`
}

// answer writes the outbox's decision: outcome when err is nil, the refusal's code when
// the outbox refused, and unavailable when it failed.
func (cfg Config) answer(w http.ResponseWriter, r *http.Request, action string, err error, outcome string) {
	if err == nil {
		cfg.writeJSON(w, http.StatusOK, outcomeResponse{Outcome: outcome})
		return
	}
	for _, refusal := range outboxRefusals {
		if errors.Is(err, refusal.err) {
			cfg.writeError(w, refusal.status, refusal.code, err.Error())
			return
		}
	}
	id, _ := IdentityFrom(r.Context())
	cfg.Logger.Error("cell gateway: "+action, "cell_id", id.CellID, "error", err)
	cfg.writeError(w, http.StatusServiceUnavailable, codeUnavailable, "the outbox is unavailable")
}

// claimOf is the claim a reply acts under: the command of the path, the claim of the
// body and the cell of the certificate.
func claimOf(r *http.Request, claimID string) ports.DeliveryClaim {
	id, _ := IdentityFrom(r.Context())
	return ports.DeliveryClaim{CellID: id.CellID, CommandID: r.PathValue("id"), ClaimID: claimID}
}

type acknowledgeRequest struct {
	ClaimID        string `json:"claim_id"`
	ResourceUID    string `json:"resource_uid"`
	Generation     int64  `json:"generation"`
	SnapshotDigest string `json:"snapshot_digest"`
	ReplacesUID    string `json:"replaces_uid,omitempty"`
}

// acknowledge is AckAttempt's Accept: the reply of the attempt, with what the agent read
// back. The same reply sent again, after its answer was lost, is accepted again.
func (cfg Config) acknowledge(w http.ResponseWriter, r *http.Request) {
	var req acknowledgeRequest
	if !cfg.decode(w, r, "acknowledgement", &req) {
		return
	}
	err := cfg.Outbox.Acknowledge(r.Context(), ports.DeliveryAck{
		Claim: claimOf(r, req.ClaimID), ResourceUID: req.ResourceUID, Generation: req.Generation,
		SnapshotDigest: req.SnapshotDigest, ReplacesUID: req.ReplacesUID,
	})
	cfg.answer(w, r, "acknowledge", err, "acknowledged")
}

type deferRequest struct {
	ClaimID           string `json:"claim_id"`
	RetryAfterSeconds int64  `json:"retry_after_seconds"`
	Reason            string `json:"reason"`
}

// deferCommand gives a claimed command back, to be claimed again after the delay.
func (cfg Config) deferCommand(w http.ResponseWriter, r *http.Request) {
	var req deferRequest
	if !cfg.decode(w, r, "deferral", &req) {
		return
	}
	if req.RetryAfterSeconds < 0 || req.RetryAfterSeconds > int64(MaxRetryAfter/time.Second) {
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest,
			fmt.Sprintf("retry_after_seconds %d is outside 0 to %d", req.RetryAfterSeconds, int64(MaxRetryAfter/time.Second)))
		return
	}
	if !cfg.validReason(w, req.Reason) {
		return
	}
	retryAfter := time.Duration(req.RetryAfterSeconds) * time.Second
	cfg.answer(w, r, "defer", cfg.Outbox.Defer(r.Context(), claimOf(r, req.ClaimID), retryAfter, req.Reason), "deferred")
}

type failRequest struct {
	ClaimID string `json:"claim_id"`
	Reason  string `json:"reason"`
}

// fail ends a claimed command with an error no retry can fix.
func (cfg Config) fail(w http.ResponseWriter, r *http.Request) {
	var req failRequest
	if !cfg.decode(w, r, "failure", &req) {
		return
	}
	if !cfg.validReason(w, req.Reason) {
		return
	}
	cfg.answer(w, r, "fail", cfg.Outbox.Fail(r.Context(), claimOf(r, req.ClaimID), req.Reason), "failed")
}

// validReason answers 400 and returns false for an empty reason or one above
// maxReasonBytes: the reason is what an operator reads on the command.
func (cfg Config) validReason(w http.ResponseWriter, reason string) bool {
	if reason == "" || len(reason) > maxReasonBytes {
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest,
			fmt.Sprintf("the reason has %d bytes, want 1 to %d", len(reason), maxReasonBytes))
		return false
	}
	return true
}

type statusRequest struct {
	EnvironmentUID     string `json:"environment_uid"`
	ResourceUID        string `json:"resource_uid"`
	Seq                int64  `json:"seq"`
	PlacementEpoch     int64  `json:"placement_epoch"`
	Revision           int64  `json:"revision"`
	Generation         int64  `json:"generation"`
	ObservedGeneration int64  `json:"observed_generation"`
	Ready              bool   `json:"ready"`
	SnapshotDigest     string `json:"snapshot_digest"`
}

// reportStatus is StatusBinding's Receive: one status of an environment in the cell of the
// certificate. A cell reporting an environment of another cell reports into its own state
// of that environment, which it never acknowledged, and gets status_stale.
func (cfg Config) reportStatus(w http.ResponseWriter, r *http.Request) {
	var req statusRequest
	if !cfg.decode(w, r, "status", &req) {
		return
	}
	id, _ := IdentityFrom(r.Context())
	err := cfg.Outbox.ReportStatus(r.Context(), ports.DeliveryStatus{
		CellID: id.CellID, EnvironmentUID: req.EnvironmentUID, ResourceUID: req.ResourceUID, Seq: req.Seq,
		PlacementEpoch: req.PlacementEpoch, Revision: req.Revision, Generation: req.Generation,
		ObservedGeneration: req.ObservedGeneration, Ready: req.Ready, SnapshotDigest: req.SnapshotDigest,
	})
	cfg.answer(w, r, "report a status", err, "accepted")
}
