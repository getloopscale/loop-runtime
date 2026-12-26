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
	// RouteStatusVersions returns the status versions of some of the cell's environments.
	RouteStatusVersions = "POST /v1/cell/statuses/versions"
	// RouteObserve opens one report of the cell's observation session; the report's
	// statuses follow it.
	RouteObserve = "POST /v1/cell/observation"
)

// RouteRetired confirms that the cell retired the environment of a retire command.
const RouteRetired = "POST /v1/cell/commands/{id}/retired"

// The paths of the routes. A command ID is a UUID the gateway handed out.
const (
	claimPath    = "/v1/cell/commands/claim"
	statusPath   = "/v1/cell/statuses"
	versionsPath = "/v1/cell/statuses/versions"
	observePath  = "/v1/cell/observation"
)

func commandPath(id, action string) string { return "/v1/cell/commands/" + id + "/" + action }

// MaxRequestBytes bounds every request body but a Status's.
const MaxRequestBytes = 4 << 10

// MaxStatusRequestBytes bounds a Status's body: room for MaxComponents components with
// every field at the most the release's status holds (MaxStatusBytesHoldTheLargestStatus).
const MaxStatusRequestBytes = 32 << 10

// MaxVersionsRequestBytes bounds a StatusVersionsRequest's body: MaxVersionsBatch
// environment UIDs, each with its candidate at the largest epoch and revision
// (TestMaxVersionsRequestHoldsTheLargestBatch).
const MaxVersionsRequestBytes = 12 << 10

// MaxRequestBytesOf is the bound of the body of a request to path.
func MaxRequestBytesOf(path string) int {
	switch path {
	case statusPath:
		return MaxStatusRequestBytes
	case versionsPath:
		return MaxVersionsRequestBytes
	}
	return MaxRequestBytes
}

// MaxRetryAfter bounds how long a cell may give a command back for.
const MaxRetryAfter = time.Hour

// MaxVersionsBatch bounds the environments one StatusVersionsRequest names, so the request
// fits in MaxVersionsRequestBytes.
const MaxVersionsBatch = 64

// MaxReasonBytes bounds the reason a cell gives for deferring or failing a command.
const MaxReasonBytes = 1024

// The kinds of command.
const (
	// CommandApply writes the revision's EnvironmentRelease.
	CommandApply = "apply"
	// CommandRetire removes what the cell holds of the environment.
	CommandRetire = "retire"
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
//   - status_stale: the outbox did not take the status: its version is not the current
//     one, or it is not of the acknowledged key. The agent drops it, gets the version
//     again and reads the release again.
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
)

// The outcomes of a reply the outbox took.
const (
	OutcomeAcknowledged = "acknowledged"
	OutcomeDeferred     = "deferred"
	OutcomeFailed       = "failed"
	OutcomeAccepted     = "accepted"
	// OutcomeUnchanged: the status is the one the outbox holds; nothing changed.
	OutcomeUnchanged = "unchanged"
	// OutcomeOpened and OutcomeTaken answer an Observation that opened the cell's next
	// observation session or was its next report; OutcomeStale one older than the
	// session's latest, or of a session already replaced.
	OutcomeOpened = "opened"
	OutcomeTaken  = "taken"
	OutcomeStale  = "stale"
)

// AgentProtocol is the version of this contract an agent speaks, sent with every claim.
// Version 2 adds Command.RestoreGeneration, which the agent writes into the release
// (#1309). The gateway hands commands only to an agent of at least
// MinAgentProtocol: an older agent would write a release without the generation, and
// the cell's admission policy refuses that write once a restore fenced the release.
const AgentProtocol int32 = 2

// MinAgentProtocol is the oldest agent protocol the gateway serves claims to, but for
// LegacyAgentProtocol.
const MinAgentProtocol int32 = 2

// LegacyAgentProtocol is what an agent built before AgentProtocol sends: no version at all.
// The gateway still serves it while the database records no restore, every command at
// restore generation 1: the release it writes without a generation reads as generation 1
// (RestoreGenerationOf), the command's own. A core upgraded before its cells (the deploy
// syncs the core first) keeps delivering to them that way (#1309). It goes once no cell sends
// it (#2000).
const LegacyAgentProtocol int32 = 0

// ClaimRequest asks for up to Batch due commands of the cell. ProtocolVersion is the
// agent's AgentProtocol; an agent built before it sends none (LegacyAgentProtocol), and the
// gateway answers 400 once a restore is on record.
type ClaimRequest struct {
	Batch           int32 `json:"batch"`
	ProtocolVersion int32 `json:"protocol_version"`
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
	// SnapshotDigest is the hex SHA-256 of the snapshot's canonical bytes, Snapshot decoded.
	SnapshotDigest string `json:"snapshot_digest"`
	Snapshot       []byte `json:"snapshot"`
	// SnapshotEncoding is Snapshot's encoding: the identity, which an agent of an earlier
	// release reads as the only one, or one the claim's SnapshotEncodingsHeader named.
	SnapshotEncoding string `json:"snapshot_encoding,omitempty"`
	// RestoreGeneration is the restore generation of the API database that handed the
	// command out, 1 for a database never restored. The agent writes it into the release
	// as spec.restoreGeneration.
	RestoreGeneration int64 `json:"restore_generation"`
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

// Retirement confirms a claimed retire command: the cell holds nothing of the environment
// any more. The agent sends it only once the cell ended the environment, and again after a
// lost answer; the outbox takes the same confirmation twice and changes nothing the second
// time.
type Retirement struct {
	ClaimID string `json:"claim_id"`
}

// StatusVersionsRequest names up to MaxVersionsBatch of the cell's environments and, for
// each, in the same order, the candidate whose operation's outcome the cell asks for.
// Candidates is required: the gateway refuses a request without one per environment.
type StatusVersionsRequest struct {
	EnvironmentUIDs []string       `json:"environment_uids"`
	Candidates      []CandidateRef `json:"candidates"`
}

// CandidateRef is the epoch and revision of the release a cell holds for an environment:
// the revision it prepares, promotes or keeps. Revision 0 names none.
type CandidateRef struct {
	PlacementEpoch int64 `json:"placement_epoch"`
	Revision       int64 `json:"revision"`
}

// The outcomes of a candidate's operation (formal/delivery/ApplyDesign.tla Requery). Only
// a terminal one decides anything in the cell: the ACTIVE revision is not the outcome of
// an operation still in flight.
const (
	// CandidateNone: the API delivered no such revision to the cell, or no operation
	// recorded it.
	CandidateNone = "none"
	// CandidateInFlight: the operation has not ended; the cell keeps its candidate.
	CandidateInFlight = "in_flight"
	// CandidateSucceeded: the operation activated the revision; the cell confirms it.
	CandidateSucceeded = "succeeded"
	// CandidateFailed, CandidateCancelled and CandidateSuperseded: the operation ended
	// without activating the revision; the cell gives it up. A revision the API delivered
	// under another epoch than the one named is superseded.
	CandidateFailed     = "failed"
	CandidateCancelled  = "cancelled"
	CandidateSuperseded = "superseded"
)

// CandidateOutcomes are the outcomes a CandidateOutcome may hold.
var CandidateOutcomes = []string{CandidateNone, CandidateInFlight, CandidateSucceeded, CandidateFailed, CandidateCancelled, CandidateSuperseded}

// TerminalCandidate reports whether an outcome ends the candidate's operation.
func TerminalCandidate(outcome string) bool {
	switch outcome {
	case CandidateSucceeded, CandidateFailed, CandidateCancelled, CandidateSuperseded:
		return true
	}
	return false
}

// CandidateOutcome is how the operation of a candidate stands, with the environment's
// ACTIVE revision beside it (0 while it has none), which decides nothing.
type CandidateOutcome struct {
	Outcome        string `json:"outcome"`
	ActiveRevision int64  `json:"active_revision"`
}

// StatusVersionsResponse holds, for each environment of the request and in its order, the
// status version (0 for one the cell never acknowledged) and the outcome of its candidate.
// Both are required.
type StatusVersionsResponse struct {
	Versions []int64            `json:"versions"`
	Outcomes []CandidateOutcome `json:"outcomes"`
}

// Observation opens one report of the cell's observation session (formal/delivery/
// CellDeadlines.tla Connect). SessionID is new for every process of the agent and every
// leadership term; ReportSeq grows from 1 within the session. The answer's outcome is
// OutcomeOpened, OutcomeTaken, OutcomeUnchanged or OutcomeStale.
type Observation struct {
	SessionID string `json:"session_id"`
	ReportSeq int64  `json:"report_seq"`
}

// Component is the health of one component of a release, as the release's status holds
// it.
type Component struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	Epoch      int64  `json:"epoch"`
	Revision   int64  `json:"revision"`
	Generation int64  `json:"generation"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
}

// The reasons an agent could not observe an environment (Status.UnavailableReason).
const (
	UnavailableDuplicateRegistration = "DUPLICATE_REGISTRATION"
	UnavailableAppNamespaceAmbiguous = "APP_NAMESPACE_AMBIGUOUS"
	UnavailableReleaseMissing        = "RELEASE_MISSING"
	UnavailableReadFailed            = "READ_FAILED"
)

// Status is one observation of an environment's EnvironmentRelease in the cell, in one
// report of the cell's observation session. With UnavailableReason set, the agent could
// not observe the environment and the release's fields are empty.
type Status struct {
	EnvironmentUID string `json:"environment_uid"`
	SessionID      string `json:"session_id"`
	ReportSeq      int64  `json:"report_seq"`
	// UnavailableReason is one of the Unavailable constants, or empty.
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	// Version is the status version the agent got before it read the release.
	Version            int64  `json:"version"`
	ResourceUID        string `json:"resource_uid"`
	PlacementEpoch     int64  `json:"placement_epoch"`
	Revision           int64  `json:"revision"`
	Generation         int64  `json:"generation"`
	ObservedGeneration int64  `json:"observed_generation"`
	Ready              bool   `json:"ready"`
	SnapshotDigest     string `json:"snapshot_digest"`
	// Components is the health of each component for the release's intent, at most
	// MaxComponents.
	Components []Component `json:"components"`
}

// MaxComponents bounds the components of one Status, as the release's status does.
const MaxComponents = 64

// OutcomeResponse is the answer to a reply the outbox took.
type OutcomeResponse struct {
	Outcome string `json:"outcome"`
}

// ErrorResponse is every refusal: Code is what the agent acts on, Error is for people.
type ErrorResponse struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}
