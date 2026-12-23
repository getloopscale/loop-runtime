// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellapi is the contract between the API's cell gateway and a cell's delivery
// agent: the routes, the bodies, the codes of the answers and a client. The gateway
// serves it over mutual TLS and takes the cell from the client certificate; no body names
// a cell.
package cellapi

import "time"

// The routes, as patterns of net/http's ServeMux.
const (
	RouteClaim        = "POST /v1/cell/commands/claim"
	RouteAcknowledge  = "POST /v1/cell/commands/{id}/acknowledge"
	RouteDefer        = "POST /v1/cell/commands/{id}/defer"
	RouteFail         = "POST /v1/cell/commands/{id}/fail"
	RouteReportStatus = "POST /v1/cell/statuses"
)

// The paths of the routes. A command ID is a UUID the gateway handed out.
const (
	claimPath  = "/v1/cell/commands/claim"
	statusPath = "/v1/cell/statuses"
)

func commandPath(id, action string) string { return "/v1/cell/commands/" + id + "/" + action }

// MaxRequestBytes bounds every request body.
const MaxRequestBytes = 4 << 10

// MaxRetryAfter bounds how long a cell may give a command back for.
const MaxRetryAfter = time.Hour

// MaxReasonBytes bounds the reason a cell gives for deferring or failing a command.
const MaxReasonBytes = 1024

// The kinds of command.
const (
	// CommandApply writes the revision's EnvironmentRelease.
	CommandApply = "apply"
	// CommandRetire removes what the cell holds of the environment.
	CommandRetire = "retire"
	// CommandRebind writes no release: the agent reads back the environment's
	// EnvironmentRelease and EnvironmentStatusRecord, creating the record when there is
	// none, and acknowledges what it read, which the API binds. The API issues one when a status came from a pair it has not bound.
	// It carries the key and snapshot the cell last acknowledged.
	CommandRebind = "rebind"
)

// The codes of the answers. The agent acts on the code, never on the message:
//
//   - invalid_request: the request is malformed; sending it again cannot succeed.
//   - unauthenticated, forbidden: the certificate is refused, or the cell is not served.
//   - unavailable: the outcome is unknown (the outbox may have acted before it failed);
//     the agent sends the same request again, which every route makes safe.
//   - claim_not_current: the claim expired or was replaced; the agent drops the command,
//     which comes back in a later claim if it is still due.
//   - digest_diverged, uid_retired, operation_not_supported: the outbox refused the
//     acknowledgement for good; the command stays as the outbox left it.
//   - status_stale: the status will never be accepted; the agent drops it.
//   - status_ahead_of_ack: the acknowledgement of the status's key can still come; the
//     agent keeps the status and reports it again after the acknowledgement.
//   - pair_not_bound: the status's resource and record are not the pair the API bound.
//     The binding comes back through the outbox (a rebind, or the pending command), so
//     the agent drops the status; its next status is judged again.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeUnauthenticated       = "unauthenticated"
	CodeForbidden             = "forbidden"
	CodeUnavailable           = "unavailable"
	CodeClaimNotCurrent       = "claim_not_current"
	CodeDigestDiverged        = "digest_diverged"
	CodeUIDRetired            = "uid_retired"
	CodeOperationNotSupported = "operation_not_supported"
	CodeStatusStale           = "status_stale"
	CodeStatusAheadOfAck      = "status_ahead_of_ack"
	CodePairNotBound          = "pair_not_bound"
)

// The outcomes of a reply the outbox took.
const (
	OutcomeAcknowledged = "acknowledged"
	OutcomeDeferred     = "deferred"
	OutcomeFailed       = "failed"
	OutcomeAccepted     = "accepted"
)

// ClaimRequest asks for up to Batch due commands of the cell.
type ClaimRequest struct {
	Batch int32 `json:"batch"`
}

// Command is a command the cell holds under a claim.
type Command struct {
	ID             string    `json:"id"`
	ClaimID        string    `json:"claim_id"`
	ClaimExpiresAt time.Time `json:"claim_expires_at"`
	TenantID       string    `json:"tenant_id"`
	EnvironmentUID string    `json:"environment_uid"`
	PlacementEpoch int64     `json:"placement_epoch"`
	Revision       int64     `json:"revision"`
	Kind           string    `json:"kind"`
	OperationID    string    `json:"operation_id"`
	OperationKind  string    `json:"operation_kind"`
	// SnapshotDigest is the hex SHA-256 of Snapshot.
	SnapshotDigest string `json:"snapshot_digest"`
	Snapshot       []byte `json:"snapshot"`
}

// ClaimResponse is the commands one claim hands the cell.
type ClaimResponse struct {
	Commands []Command `json:"commands"`
}

// Acknowledgement is AckAttempt's reply: what the agent read back from the cell after it
// took the claim, and wrote the command when it is an apply.
type Acknowledgement struct {
	ClaimID string `json:"claim_id"`
	// ResourceUID, Generation and SnapshotDigest are the EnvironmentRelease's.
	ResourceUID    string `json:"resource_uid"`
	Generation     int64  `json:"generation"`
	SnapshotDigest string `json:"snapshot_digest"`
	// RecordUID is the environment's EnvironmentStatusRecord's. The API binds the pair.
	RecordUID string `json:"record_uid"`
}

// Deferral gives a claimed command back, to be claimed again after RetryAfterSeconds.
type Deferral struct {
	ClaimID           string `json:"claim_id"`
	RetryAfterSeconds int64  `json:"retry_after_seconds"`
	Reason            string `json:"reason"`
}

// Failure ends a claimed command with an error no retry can fix.
type Failure struct {
	ClaimID string `json:"claim_id"`
	Reason  string `json:"reason"`
}

// Status is one observation of an environment's EnvironmentRelease in the cell.
type Status struct {
	EnvironmentUID string `json:"environment_uid"`
	ResourceUID    string `json:"resource_uid"`
	// RecordUID is the EnvironmentStatusRecord Seq was reserved in.
	RecordUID          string `json:"record_uid"`
	Seq                int64  `json:"seq"`
	PlacementEpoch     int64  `json:"placement_epoch"`
	Revision           int64  `json:"revision"`
	Generation         int64  `json:"generation"`
	ObservedGeneration int64  `json:"observed_generation"`
	Ready              bool   `json:"ready"`
	SnapshotDigest     string `json:"snapshot_digest"`
}

// OutcomeResponse is the answer to a reply the outbox took.
type OutcomeResponse struct {
	Outcome string `json:"outcome"`
}

// ErrorResponse is every refusal: Code is what the agent acts on, Error is for people.
type ErrorResponse struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}
