// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// outboxRefusals maps each refusal of the outbox to the answer the agent acts on. Any
// other error is the outbox failing, and the agent sends the same request again.
var outboxRefusals = []struct {
	err    error
	status int
	code   string
}{
	{ports.ErrDeliveryInvalidRequest, http.StatusBadRequest, cellapi.CodeInvalidRequest},
	{ports.ErrDeliveryClaimNotCurrent, http.StatusConflict, cellapi.CodeClaimNotCurrent},
	{ports.ErrDeliveryDigestDiverged, http.StatusConflict, cellapi.CodeDigestDiverged},
	{ports.ErrDeliveryUIDRetired, http.StatusConflict, cellapi.CodeUIDRetired},
	{ports.ErrDeliveryOperationNotSupported, http.StatusConflict, cellapi.CodeOperationNotSupported},
	{ports.ErrDeliveryStatusStale, http.StatusConflict, cellapi.CodeStatusStale},
}

// answer writes the outbox's decision: outcome when err is nil, the refusal's code when
// the outbox refused, and unavailable when it failed.
func (cfg Config) answer(w http.ResponseWriter, r *http.Request, action string, err error, outcome string) {
	if err == nil {
		cfg.writeJSON(w, http.StatusOK, cellapi.OutcomeResponse{Outcome: outcome})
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
	cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the outbox is unavailable")
}

// claimOf is the claim a reply acts under: the command of the path, the claim of the
// body and the cell of the certificate.
func claimOf(r *http.Request, claimID string) ports.DeliveryClaim {
	id, _ := IdentityFrom(r.Context())
	return ports.DeliveryClaim{CellID: id.CellID, CommandID: r.PathValue("id"), ClaimID: claimID}
}

// acknowledge is AckAttempt's Accept and StatusVersion's Ack: the reply of the attempt,
// with the release the agent read back after its claim. The same reply sent again, after
// its answer was lost, is accepted again.
func (cfg Config) acknowledge(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Acknowledgement
	if !cfg.decode(w, r, "acknowledgement", &req) {
		return
	}
	err := cfg.Outbox.Acknowledge(r.Context(), ports.DeliveryAck{
		Claim: claimOf(r, req.ClaimID), ResourceUID: req.ResourceUID,
		Generation: req.Generation, SnapshotDigest: req.SnapshotDigest,
	})
	cfg.answer(w, r, "acknowledge", err, cellapi.OutcomeAcknowledged)
}

// deferCommand gives a claimed command back, to be claimed again after the delay.
func (cfg Config) deferCommand(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Deferral
	if !cfg.decode(w, r, "deferral", &req) {
		return
	}
	if req.RetryAfterSeconds < 0 || req.RetryAfterSeconds > int64(cellapi.MaxRetryAfter/time.Second) {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			fmt.Sprintf("retry_after_seconds %d is outside 0 to %d", req.RetryAfterSeconds, int64(cellapi.MaxRetryAfter/time.Second)))
		return
	}
	if !cfg.validReason(w, req.Reason) {
		return
	}
	retryAfter := time.Duration(req.RetryAfterSeconds) * time.Second
	cfg.answer(w, r, "defer", cfg.Outbox.Defer(r.Context(), claimOf(r, req.ClaimID), retryAfter, req.Reason), cellapi.OutcomeDeferred)
}

// fail ends a claimed command with an error no retry can fix.
func (cfg Config) fail(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Failure
	if !cfg.decode(w, r, "failure", &req) {
		return
	}
	if !cfg.validReason(w, req.Reason) {
		return
	}
	cfg.answer(w, r, "fail", cfg.Outbox.Fail(r.Context(), claimOf(r, req.ClaimID), req.Reason), cellapi.OutcomeFailed)
}

// retired takes the cell's confirmation that it retired the environment of a claimed retire
// command (DeliveryProtocol.tla ConfirmDeleted). The body carries only the claim; the outbox
// refuses a claim that is not current and a command that is not a retirement, and takes the
// same confirmation again after a lost answer without changing anything.
func (cfg Config) retired(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Retirement
	if !cfg.decode(w, r, "retirement", &req) {
		return
	}
	cfg.answer(w, r, "confirm a retirement", cfg.Outbox.ConfirmRetirement(r.Context(), claimOf(r, req.ClaimID)), cellapi.OutcomeAcknowledged)
}

// validReason answers 400 and returns false for an empty reason or one above
// cellapi.MaxReasonBytes: the reason is what an operator reads on the command.
func (cfg Config) validReason(w http.ResponseWriter, reason string) bool {
	if reason == "" || len(reason) > cellapi.MaxReasonBytes {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			fmt.Sprintf("the reason has %d bytes, want 1 to %d", len(reason), cellapi.MaxReasonBytes))
		return false
	}
	return true
}

// reportStatus is StatusVersion's Receive: one status of an environment in the cell of the
// certificate, taken only at the version the outbox holds. A cell reporting an environment
// of another cell reports into its own state of that environment, which it never
// acknowledged: it gets status_stale.
func (cfg Config) reportStatus(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Status
	if !cfg.decode(w, r, "status", &req) {
		return
	}
	id, _ := IdentityFrom(r.Context())
	if len(req.Components) > cellapi.MaxComponents {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			fmt.Sprintf("%d components, above %d", len(req.Components), cellapi.MaxComponents))
		return
	}
	components := make([]ports.DeliveryComponent, len(req.Components))
	for i, c := range req.Components {
		components[i] = ports.DeliveryComponent(c)
	}
	changed, err := cfg.Outbox.ReportStatus(r.Context(), ports.DeliveryStatus{
		CellID: id.CellID, EnvironmentUID: req.EnvironmentUID, Version: req.Version, ResourceUID: req.ResourceUID,
		PlacementEpoch: req.PlacementEpoch, Revision: req.Revision, Generation: req.Generation,
		ObservedGeneration: req.ObservedGeneration, Ready: req.Ready, SnapshotDigest: req.SnapshotDigest,
		SessionID: req.SessionID, ReportSeq: req.ReportSeq, Components: components,
		UnavailableReason: ports.DeliveryObservationReason(req.UnavailableReason),
	})
	outcome := cellapi.OutcomeAccepted
	if !changed {
		outcome = cellapi.OutcomeUnchanged
	}
	cfg.answer(w, r, "report a status", err, outcome)
}

// observe is CellDeadlines' Connect and the instant a report is taken: it opens one report
// of the observation session of the certificate's cell. The report's statuses follow it.
func (cfg Config) observe(w http.ResponseWriter, r *http.Request) {
	var req cellapi.Observation
	if !cfg.decode(w, r, "observation", &req) {
		return
	}
	id, _ := IdentityFrom(r.Context())
	outcome, err := cfg.Outbox.ObserveCell(r.Context(), ports.CellReport{CellID: id.CellID, SessionID: req.SessionID, ReportSeq: req.ReportSeq})
	cfg.answer(w, r, "observe the cell", err, string(outcome))
}

// statusVersions is StatusVersion's GetVersion for up to cellapi.MaxVersionsBatch of the
// cell's environments: the agent gets them before it reads the releases. With each version
// it answers how the operation of the candidate the agent names for the environment stands
// (ApplyDesign.tla Requery): the cell learns there whether the API activated its candidate
// or ended it. A request without one candidate per environment is refused.
func (cfg Config) statusVersions(w http.ResponseWriter, r *http.Request) {
	var req cellapi.StatusVersionsRequest
	if !cfg.decode(w, r, "status versions", &req) {
		return
	}
	if len(req.EnvironmentUIDs) > cellapi.MaxVersionsBatch {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			fmt.Sprintf("%d environments, above %d", len(req.EnvironmentUIDs), cellapi.MaxVersionsBatch))
		return
	}
	if req.Candidates == nil || len(req.Candidates) != len(req.EnvironmentUIDs) {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			fmt.Sprintf("%d candidates for %d environments: the request names one per environment", len(req.Candidates), len(req.EnvironmentUIDs)))
		return
	}
	id, _ := IdentityFrom(r.Context())
	versions, err := cfg.Outbox.StatusVersions(r.Context(), id.CellID, req.EnvironmentUIDs)
	if err != nil {
		cfg.answer(w, r, "status versions", err, "")
		return
	}
	candidates := make([]ports.DeliveryCandidate, len(req.Candidates))
	for i, c := range req.Candidates {
		candidates[i] = ports.DeliveryCandidate{EnvironmentUID: req.EnvironmentUIDs[i], PlacementEpoch: c.PlacementEpoch, Revision: c.Revision}
	}
	found, err := cfg.Outbox.CandidateOutcomes(r.Context(), id.CellID, candidates)
	if err != nil {
		cfg.answer(w, r, "candidate outcomes", err, "")
		return
	}
	outcomes := make([]cellapi.CandidateOutcome, len(found))
	for i, o := range found {
		outcomes[i] = cellapi.CandidateOutcome{Outcome: o.Outcome, ActiveRevision: o.ActiveRevision}
	}
	cfg.writeJSON(w, http.StatusOK, cellapi.StatusVersionsResponse{Versions: versions, Outcomes: outcomes})
}
