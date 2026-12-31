// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package errors defines typed error types for all LoopRuntime components.
// All errors carry a code and message; HTTP transport mapping lives
// in the sub-package pkg/errors/http (per ADR-0030 + gate PKG-G15).
//
// Stage C of the T2.3 staged rollout (CONDITION-2): the legacy
// HTTPStatus field has been REMOVED from LoopRuntimeError. Callers that
// need the HTTP status code MUST use:
//
//	import errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
//	status := errorshttp.Status(err)
//
// See CLAUDE.md Rule 8.
package errors

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/domain"
)

// stackDepth bounds frame capture in WrapWithStack — 32 frames is
// enough for any realistic LoopRuntime call chain (handler → service → store →
// driver), and bounded so cost stays in the ~150ns range.
const stackDepth = 32

// Sprint 8 plan qa-sprint8-cleanup-2026-06-25 T1.1 — precompiled regex
// for trace-id composition helpers (isUsefulDetail / composeMessageWithTraceID).
var (
	placeholderRE = regexp.MustCompile(`<[^>]+>`)
	whitespaceRE  = regexp.MustCompile(`\s+`)
)

// LoopRuntimeError is a typed, transport-agnostic error.
// It carries a machine-readable Code and a human Message; HTTP status
// mapping is the responsibility of pkg/errors/http.Status (ADR-0030).
type LoopRuntimeError struct {
	// Code is a machine-readable error code (e.g., "LOCK_TIMEOUT").
	Code string

	// Message is a human-readable error description with context.
	Message string

	// Cause is the underlying error that caused this LoopRuntimeError.
	// Exposed via Unwrap() for use with errors.Is/errors.As chains.
	Cause error

	// stack is an optional cached snapshot of program counters captured
	// by WrapWithStack. nil means no stack was requested. Resolved
	// lazily by StackTrace() to avoid the cost of symbolication when
	// the trace is never inspected.
	stack []uintptr
}

// Error implements the error interface.
func (e *LoopRuntimeError) Error() string {
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// Is checks whether the target error has the same code as this LoopRuntimeError.
// This enables errors.Is() support for comparing error codes.
//
// NOTE: Only the Code field is compared. HTTPStatus is intentionally excluded
// because factory functions (e.g. NewLockTimeout) may return errors with the
// same code but different messages/statuses. Callers that need the HTTP status
// should use errors.As to extract the actual LoopRuntimeError, not the sentinel.
func (e *LoopRuntimeError) Is(target error) bool {
	t, ok := target.(*LoopRuntimeError)
	if !ok {
		return false
	}
	return e.Code == t.Code
}

// Unwrap returns the underlying cause, enabling errors.Is/errors.As chains.
func (e *LoopRuntimeError) Unwrap() error {
	return e.Cause
}

// NewLoopRuntimeError creates a new LoopRuntimeError with the given code and message.
//
// A LoopRuntimeError carries no HTTP status: it is resolved at the transport
// boundary by pkg/errors/http.Status from the code (ADR-0030).
func NewLoopRuntimeError(code, message string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    code,
		Message: message,
	}
}

// Wrap returns a new LoopRuntimeError with the same code but with additional
// context prepended to the message. HTTP status is resolved by the
// registry at the transport boundary, so wrapping does not carry an
// explicit status code (per ADR-0030 + gate PKG-G15).
func (e *LoopRuntimeError) Wrap(context string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    e.Code,
		Message: fmt.Sprintf("%s: %s", context, e.Message),
		Cause:   e,
		// Carry forward any stack the source already captured. Wrap()
		// itself does NOT capture — call WrapWithStack() to do that.
		stack: e.stack,
	}
}

// WrapWithStack behaves like Wrap but additionally captures the caller's
// stack frames (up to stackDepth). The capture happens once: if the
// receiver already has a stack, the existing frames are preserved
// (origin matters more than re-wrap site).
//
// Use this in error paths where you need full diagnostic context
// (request middleware, top-level recover, internal panics surfaced as
// errors). For routine domain errors prefer Wrap() — the stack capture
// costs ~150ns and most errors don't need it.
//
// StackTrace() resolves the captured PCs to a human-readable string
// when called. ToJSON() does NOT include the stack to avoid leaking
// internals through API responses.
//
// Per pkg-sota-faang-grade-plan T1.6 + gate PKG-G08.
func (e *LoopRuntimeError) WrapWithStack(context string) *LoopRuntimeError {
	wrapped := &LoopRuntimeError{
		Code:    e.Code,
		Message: fmt.Sprintf("%s: %s", context, e.Message),
		Cause:   e,
		stack:   e.stack,
	}
	if wrapped.stack == nil {
		wrapped.stack = captureStack(2) // skip captureStack + WrapWithStack
	}
	return wrapped
}

// StackTrace returns a human-readable representation of the captured
// stack. Returns "" when the receiver was not produced by
// WrapWithStack.
func (e *LoopRuntimeError) StackTrace() string {
	if len(e.stack) == 0 {
		return ""
	}
	frames := runtime.CallersFrames(e.stack)
	var b strings.Builder
	for {
		f, more := frames.Next()
		fmt.Fprintf(&b, "%s\n\t%s:%d\n", f.Function, f.File, f.Line)
		if !more {
			break
		}
	}
	return b.String()
}

// captureStack snapshots up to stackDepth program counters starting
// `skip` frames above the caller. Cost is ~150ns; safe to call from
// hot paths.
func captureStack(skip int) []uintptr {
	pcs := make([]uintptr, stackDepth)
	n := runtime.Callers(skip+1, pcs) // +1 to skip captureStack itself
	return pcs[:n]
}

// ToJSON returns a map suitable for JSON serialization in API responses.
func (e *LoopRuntimeError) ToJSON() map[string]string {
	return map[string]string{
		"code":    e.Code,
		"message": e.Message,
	}
}

// Predefined errors for common failure scenarios.
var (
	// ErrLockTimeout is returned when an environment lock cannot be acquired
	// within the 5-second timeout (spec §4.2).
	ErrLockTimeout = &LoopRuntimeError{
		Code:    "LOCK_TIMEOUT",
		Message: "another change to this environment holds its lock; send the request again in a moment",
	}

	// ErrDeliveryOperationConflict is returned when an operation ID of the delivery outbox
	// already asked for something else: another kind, content, release or source. Sending
	// the same request again gets the same refusal.
	ErrDeliveryOperationConflict = &LoopRuntimeError{
		Code:    "DELIVERY_OPERATION_CONFLICT",
		Message: "this operation already asked for another change to the environment",
	}

	// ErrRollbackNotSupported is returned for a rollback of an environment its cell's operator
	// delivers: the delivery outbox carries no rollback before slice 1 (#1658). Nothing changed.
	ErrRollbackNotSupported = &LoopRuntimeError{
		Code:    "ROLLBACK_NOT_SUPPORTED",
		Message: "this environment is delivered by its cell's operator, which cannot roll back yet; nothing was changed",
	}

	// ErrOperationInProgress refuses a change that cannot wait behind another operation of the
	// environment, such as the removal of its last app (#1999). Nothing changed.
	ErrOperationInProgress = &LoopRuntimeError{
		Code:    "OPERATION_IN_PROGRESS",
		Message: "another operation of this environment is running or waiting; wait for it to end and send the request again",
	}

	// ErrRemovalStale refuses the removal of an app prepared from a release or configuration
	// the environment no longer has (#1999). Nothing changed.
	ErrRemovalStale = &LoopRuntimeError{
		Code:    "REMOVAL_STALE",
		Message: "the environment changed while the removal was prepared; nothing was changed, send the request again",
	}

	// ErrAppNotFound is returned for an app the environment's active release does not run.
	ErrAppNotFound = &LoopRuntimeError{
		Code:    "APP_NOT_FOUND",
		Message: "the environment's active release has no app of this name",
	}

	// ErrAppNotLast refuses the removal of one app of several: only the environment's last app
	// can be removed for now (#1999). Nothing changed.
	ErrAppNotLast = &LoopRuntimeError{
		Code:    "APP_NOT_LAST",
		Message: "only the environment's last app can be removed for now; deploy without the app instead, nothing was changed",
	}

	// ErrAppRemovalNotSupported refuses the removal of an app of an environment its cell's
	// operator does not deliver: that is the only path that removes one. Nothing changed.
	ErrAppRemovalNotSupported = &LoopRuntimeError{
		Code:    "APP_REMOVAL_NOT_SUPPORTED",
		Message: "this environment is not delivered by its cell's operator, which is the only path that removes an app; nothing was changed",
	}

	// ErrEnvironmentAlreadyPaused refuses a pause of an environment whose last pause or
	// resume asked for is a pause. A pause sent again under its own Idempotency-Key answers
	// that pause instead. Nothing changed.
	ErrEnvironmentAlreadyPaused = &LoopRuntimeError{
		Code:    "ENVIRONMENT_ALREADY_PAUSED",
		Message: "this environment is already paused or a pause of it is under way; resume it first, nothing was changed",
	}

	// ErrEnvironmentNotPaused refuses a resume of an environment whose last pause or resume
	// asked for is not a pause. Nothing changed.
	ErrEnvironmentNotPaused = &LoopRuntimeError{
		Code:    "ENVIRONMENT_NOT_PAUSED",
		Message: "this environment is not paused, so there is nothing to resume; nothing was changed",
	}

	// ErrPauseNotSupportedOnCell refuses a pause or resume of an environment its cell's
	// operator does not deliver: that is the only path that pauses one. Nothing changed.
	ErrPauseNotSupportedOnCell = &LoopRuntimeError{
		Code:    "PAUSE_NOT_SUPPORTED_ON_CELL",
		Message: "this environment is not delivered by its cell's operator, which is the only path that pauses and resumes an environment; nothing was changed",
	}

	// ErrEnvironmentRecovering is returned for a change to an environment that left serving
	// after a database restore: nothing is delivered to it until its cell was compared with
	// the restored state. The change was not made and may be sent again later.
	ErrEnvironmentRecovering = &LoopRuntimeError{
		Code:    "ENVIRONMENT_RECOVERING",
		Message: "the environment is recovering from a database restore; send the request again in a moment",
	}

	// ErrInvalidTransition is returned when a state machine transition is
	// attempted that violates the defined state machine (spec §5).
	ErrInvalidTransition = &LoopRuntimeError{
		Code:    "INVALID_TRANSITION",
		Message: "invalid state transition",
	}

	// ErrTenantNotFound is returned when a referenced tenant does not exist.
	ErrTenantNotFound = &LoopRuntimeError{
		Code:    "TENANT_NOT_FOUND",
		Message: "tenant not found",
	}

	// ErrProjectNotFound is returned when a referenced project does not exist.
	ErrProjectNotFound = &LoopRuntimeError{
		Code:    "PROJECT_NOT_FOUND",
		Message: "project not found",
	}

	// ErrBuildNotFound is returned when a referenced build does not exist.
	ErrBuildNotFound = &LoopRuntimeError{
		Code:    "BUILD_NOT_FOUND",
		Message: "build not found",
	}

	// ErrReleaseNotFound is returned when a referenced release does not exist.
	ErrReleaseNotFound = &LoopRuntimeError{
		Code:    "RELEASE_NOT_FOUND",
		Message: "release not found",
	}

	// ErrPreviewNotFound is returned when a referenced preview environment
	// does not exist or has been soft-deleted (Sprint 5).
	ErrPreviewNotFound = &LoopRuntimeError{
		Code:    "PREVIEW_NOT_FOUND",
		Message: "preview environment not found",
	}

	// ErrArtifactNotFound is returned when a shared artifact does not exist or the
	// caller may not open it. The two answers are the same so a link does not
	// tell a stranger that a private artifact exists.
	ErrArtifactNotFound = &LoopRuntimeError{
		Code:    "ARTIFACT_NOT_FOUND",
		Message: "artifact not found",
	}

	// ErrNoActiveRelease is returned when rollback or promote is attempted but
	// the target environment has no active release. Shared by both flows so the
	// message must stay neutral (no "rollback"/"promote"/"source environment"
	// wording). Regression: loop-console#166 (CRITICAL) — user hit the pre-fix
	// promote-flavored wording during a rollback path and mis-diagnosed the
	// upstream cause. Test pin: TestErrNoActiveRelease_MessageIsOperationNeutral.
	ErrNoActiveRelease = &LoopRuntimeError{
		Code:    "NO_ACTIVE_RELEASE",
		Message: "No active release found for this environment. Deploy at least once before running this operation.",
	}

	// ErrNoPreviousRelease is returned when rollback is attempted but no previous release exists.
	ErrNoPreviousRelease = &LoopRuntimeError{
		Code:    "NO_PREVIOUS_RELEASE",
		Message: "No previous release found to rollback to. Deploy at least twice before rolling back.",
	}

	// ErrReleaseImageNotRecorded is returned when a release cannot run again
	// because it did not record the image digest of one of its apps.
	ErrReleaseImageNotRecorded = &LoopRuntimeError{
		Code:    "RELEASE_IMAGE_NOT_RECORDED",
		Message: "This release did not record which image it runs, so it cannot be started again and nothing was changed. Deploy the version you want, or choose another release.",
	}

	// ErrBuildAlreadyCompleted is returned when attempting to cancel a build
	// that is already in a terminal state (SUCCEEDED, FAILED, or CANCELLED).
	ErrBuildAlreadyCompleted = &LoopRuntimeError{
		Code:    "BUILD_ALREADY_COMPLETED",
		Message: "Build already completed.",
	}

	// ErrProjectBeingDeleted refuses a deploy to a project, or an environment, whose
	// deletion is running (#1011).
	ErrProjectBeingDeleted = &LoopRuntimeError{
		Code:    "PROJECT_BEING_DELETED",
		Message: "the project or this environment is being deleted; deploy again once the deletion finishes",
	}

	// ErrDeployInProgress is returned when a deploy is already in progress
	// for the same (tenant, project, environment).
	ErrDeployInProgress = &LoopRuntimeError{
		Code:    "DEPLOY_IN_PROGRESS",
		Message: "a deploy is already in progress for this environment",
	}

	// ErrInvalidName is returned when a resource name does not conform to
	// Kubernetes naming rules (RFC 1123).
	ErrInvalidName = &LoopRuntimeError{
		Code:    "INVALID_NAME",
		Message: "resource name does not conform to RFC 1123",
	}

	// ErrIdempotencyConflict is returned when an idempotency key was already
	// used with a different request payload.
	ErrIdempotencyConflict = &LoopRuntimeError{
		Code:    "IDEMPOTENCY_CONFLICT",
		Message: "idempotency key was already used with a different request payload",
	}

	// ErrUnauthorized is returned when a request lacks valid authentication.
	ErrUnauthorized = &LoopRuntimeError{
		Code:    "UNAUTHORIZED",
		Message: "not authenticated",
	}

	// ErrInvalidRequest is returned when the request body cannot be parsed.
	ErrInvalidRequest = &LoopRuntimeError{
		Code:    "INVALID_REQUEST",
		Message: "invalid request body",
	}

	// ErrProjectExists is returned when a project with the same name
	// already exists within a tenant.
	ErrProjectExists = &LoopRuntimeError{
		Code:    "PROJECT_EXISTS",
		Message: "a project with this name already exists in your team",
	}

	// ErrInternalError is returned for unexpected server-side failures.
	ErrInternalError = &LoopRuntimeError{
		Code:    "INTERNAL_ERROR",
		Message: "Something went wrong. Try again, or check `loopscale status` for details. If the problem persists, contact support.",
	}

	// ErrPayloadTooLarge is returned when the request body exceeds the size limit.
	ErrPayloadTooLarge = &LoopRuntimeError{
		Code:    "PAYLOAD_TOO_LARGE",
		Message: "request body exceeds the maximum allowed size",
	}

	// ErrValidationFailed is returned when input validation fails with field-specific details.
	ErrValidationFailed = &LoopRuntimeError{
		Code:    "VALIDATION_FAILED",
		Message: "validation failed",
	}

	// ErrFrontendMustBeStatic is returned when a frontend app doesn't use render: static.
	// MEET-2026-03-29-016: All frontends are served from CDN, zero pods.
	ErrFrontendMustBeStatic = &LoopRuntimeError{
		Code:    "FRONTEND_MUST_BE_STATIC",
		Message: "frontend apps must use static delivery. Add 'render: static' to your loopzero.yaml",
	}

	// ErrPodLimitExceeded is returned when a project has more than 1 server or 1 worker.
	// MEET-2026-03-29-016: Max 1 API service + 1 background worker per project.
	ErrPodLimitExceeded = &LoopRuntimeError{
		Code:    "POD_LIMIT_EXCEEDED",
		Message: "project exceeds the maximum of 1 API service and 1 background worker",
	}

	// ErrMissingField is returned when a required field is missing from the request.
	ErrMissingField = &LoopRuntimeError{
		Code:    "MISSING_FIELD",
		Message: "a required field is missing",
	}

	// ErrSourceUploadFailed is the neutral fallback returned when pushing the
	// bundle to the source store fails AND the typed PushBundleError mapping
	// (PushBundleErrorReason.Summary in api/internal/source) cannot identify a
	// specific reason. Sprint 4 plan qa-sprint4-cleanup-2026-06-25 T3.3
	// (closes loop-console#31): replaced the legacy actively-misleading
	// "Ensure your git history is clean and try again." text (the user's git
	// history WAS clean in the QA report; the real failure was elsewhere)
	// with a neutral fallback. Specific actionable text is now emitted by
	// reason-specific messages keyed off PushBundleError.Reason.
	ErrSourceUploadFailed = &LoopRuntimeError{
		Code:    "SOURCE_UPLOAD_FAILED",
		Message: "The source upload failed. Please retry; if the issue persists, contact support.",
	}

	// ErrSourceArchiveRejected is an uploaded bundle the platform will not build:
	// not a gzip-compressed tar, truncated or corrupt, holding a link, an
	// absolute path or a path that leaves the project, past the size or file
	// limits, or with no file at all. A Git bundle is refused the same way.
	ErrSourceArchiveRejected = &LoopRuntimeError{
		Code:    "SOURCE_ARCHIVE_REJECTED",
		Message: "The source bundle must be a gzip-compressed tar of the project with at least one file, no links, no absolute paths and no path leaving the project, within the size limits. Git bundles are not accepted: upgrade the loopscale CLI and deploy again.",
	}

	// ErrSourceNotFound is a build whose source reference resolves to no
	// archive of the tenant: nothing was uploaded or staged under it, so there
	// is nothing to build. The deploy is refused before a build exists.
	ErrSourceNotFound = &LoopRuntimeError{
		Code:    "SOURCE_NOT_FOUND",
		Message: "No uploaded source matches this commit_sha. Upload the source again, then deploy the id the upload answers with.",
	}

	// ErrSourceChanged is a build whose source reference named other bytes when
	// the build was recorded than when the request was accepted: the reference
	// was collected and published again in between. The build is failed before
	// its workflow starts, so it never builds a source the caller did not name.
	ErrSourceChanged = &LoopRuntimeError{
		Code:    "SOURCE_CHANGED",
		Message: "The source of this commit_sha changed while the build was being recorded. Deploy again to build the source it names now.",
	}

	// ErrInvalidTenantOrProject is returned when tenantID or projectID fails
	// DNS-1123 validation (Plan v1.2 T1.2). The detailed message is filled in
	// at the call site via NewLoopRuntimeError to surface which field + why.
	ErrInvalidTenantOrProject = &LoopRuntimeError{
		Code:    "INVALID_TENANT_OR_PROJECT",
		Message: "tenant or project ID must match DNS-1123 (1-63 chars, lowercase alphanumeric + hyphens, no leading/trailing hyphen)",
	}

	// ErrPlatformDegraded is returned when the deploy service circuit breaker is open.
	// The platform is temporarily unable to process sync requests (DA-7).
	ErrPlatformDegraded = &LoopRuntimeError{
		Code:    "PLATFORM_DEGRADED",
		Message: "deploy service is temporarily unavailable",
	}

	// ErrDeployServiceAuthFailed is returned when the deploy service rejects its credentials (401/403).
	// This is NOT a transient failure — the credentials are invalid and must be renewed.
	// The circuit breaker MUST NOT count this toward the open threshold (MEET-013).
	ErrDeployServiceAuthFailed = &LoopRuntimeError{
		Code:    "DEPLOY_SERVICE_AUTH_FAILED",
		Message: "deploy service credentials rejected — contact your platform administrator",
	}

	// ErrSyncOperationInProgress is returned when the deploy service has a sync already running (409).
	// MEET-2026-03-29-019: This is NOT a transient failure — the previous operation must
	// be terminated before a new sync can start. The circuit breaker MUST NOT count this
	// toward the open threshold (same exclusion pattern as ErrDeployServiceAuthFailed).
	ErrSyncOperationInProgress = &LoopRuntimeError{
		Code:    "SYNC_OPERATION_IN_PROGRESS",
		Message: "another sync operation is already in progress",
	}

	// ErrCellAtCapacity is returned when the cell's concurrent build budget
	// is full. Roadmap 07: the build admission gate returns 429 so clients
	// know to retry after a bounded wait. The response MUST include a
	// `Retry-After` header with a sensible duration.
	ErrCellAtCapacity = &LoopRuntimeError{
		Code:    "CELL_AT_CAPACITY",
		Message: "the platform is currently busy — retry in a few seconds",
	}

	// ErrCellCapacityExhausted is returned when the cell a tenant lives on
	// cannot reach the CPU or memory a deploy, a scale or a new tenant adds,
	// after what earlier admissions already reserved there (#1027). Nothing
	// was written. The response carries a `Retry-After` header; the message
	// names the cell and the shortfall.
	ErrCellCapacityExhausted = &LoopRuntimeError{
		Code:    "CELL_CAPACITY_EXHAUSTED",
		Message: "the cell has no room for this right now; retry later or contact support",
	}

	// ErrTenantBuildQuota is returned when a single tenant already has the
	// maximum allowed concurrent builds in flight. Enforces per-tenant
	// fairness so one noisy tenant cannot starve others even when the cell
	// has free capacity. Same Retry-After semantics as ErrCellAtCapacity.
	ErrTenantBuildQuota = &LoopRuntimeError{
		Code:    "TENANT_BUILD_QUOTA",
		Message: "your team has too many builds in progress — wait for one to finish",
	}

	// ErrSameEnvironment is returned when a promote request specifies the same
	// source and target environment.
	ErrSameEnvironment = &LoopRuntimeError{
		Code:    "SAME_ENVIRONMENT",
		Message: "source and target environments must be different",
	}

	// ErrReplicasExceedPlan is returned when an app requests more replicas (or
	// autoscaling.max) than the tenant's plan allows.
	// B15 (CHG-2026-04-23-B15 / MEET-2026-04-23-059).
	// Factory NewReplicasExceedPlan adds plan + cap + requested + app context.
	ErrReplicasExceedPlan = &LoopRuntimeError{
		Code:    "REPLICAS_EXCEED_PLAN",
		Message: "requested replicas exceed your plan's limit",
	}

	// ErrScalingAmbiguous is returned when both `replicas` and `autoscaling`
	// are set on the same app. The two are mutually exclusive — pick one.
	// B15 (CHG-2026-04-23-B15 / MEET-2026-04-23-059).
	ErrScalingAmbiguous = &LoopRuntimeError{
		Code:    "SCALING_AMBIGUOUS",
		Message: "'replicas' and 'autoscaling' are mutually exclusive — choose one",
	}

	// ErrProjectsExceedPlan is returned at project creation when the Account
	// already holds its plan's project cap. M4 (account-level tenancy, Phase 2):
	// the cap is per-Account, enforced at the engine's project-creation path.
	// Factory NewProjectsExceedPlan adds plan + cap + current + account context.
	ErrProjectsExceedPlan = &LoopRuntimeError{
		Code:    "PROJECTS_EXCEED_PLAN",
		Message: "your account has reached its plan's project limit",
	}
)

// NewInvalidDeployDescriptor creates an INVALID_DEPLOY_DESCRIPTOR error: the
// project's loopscale.yaml or loopzero.yaml is one a deploy refuses. message names
// the file and every problem, as the descriptor package words them.
func NewInvalidDeployDescriptor(message string) *LoopRuntimeError {
	return &LoopRuntimeError{Code: "INVALID_DEPLOY_DESCRIPTOR", Message: message}
}

// NewProjectsExceedPlan creates a PROJECTS_EXCEED_PLAN error with the plan name,
// the per-Account project cap, the account's current project count, and the
// account id. M4 — mirrors NewReplicasExceedPlan; the message carries the upgrade
// URL so the client has an actionable path (EC-4).
func NewProjectsExceedPlan(plan string, limit, current int, accountID string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "PROJECTS_EXCEED_PLAN",
		Message: fmt.Sprintf(
			"Account '%s' has %d projects — the %s plan allows up to %d. Upgrade at https://getloopscale.com/pricing or delete a project.",
			accountID, current, displayPlanName(plan), limit,
		),
	}
}

// NewReplicasExceedPlan creates a REPLICAS_EXCEED_PLAN error with plan name,
// plan cap, requested replica count, and the offending app name.
// B15 (CHG-2026-04-23-B15 / MEET-2026-04-23-059).
func NewReplicasExceedPlan(plan string, limit, requested int, appName string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "REPLICAS_EXCEED_PLAN",
		Message: fmt.Sprintf(
			"App '%s' requested %d replicas — the %s plan allows up to %d per service. Upgrade at https://getloopscale.com/pricing or lower the replica count.",
			appName, requested, displayPlanName(plan), limit,
		),
	}
}

// displayPlanName returns the product name of a plan tier; the naming rule
// lives once, on domain.PlanTier.
func displayPlanName(plan string) string {
	return domain.PlanTier(plan).DisplayName()
}

// NewLockTimeout creates a LOCK_TIMEOUT error with optional detail.
// Always returns a fresh copy to prevent mutation of the global sentinel.
func NewLockTimeout(detail string) *LoopRuntimeError {
	msg := ErrLockTimeout.Message
	if detail != "" {
		msg = detail
	}
	return &LoopRuntimeError{Code: "LOCK_TIMEOUT", Message: msg}
}

// NewInvalidTransition creates an INVALID_TRANSITION error with state context.
func NewInvalidTransition(from, event string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "INVALID_TRANSITION",
		Message: fmt.Sprintf("invalid state transition: cannot apply '%s' in state '%s'", event, from),
	}
}

// NewTenantNotFound creates a TENANT_NOT_FOUND error with tenant ID context.
func NewTenantNotFound(tenantID string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "TENANT_NOT_FOUND",
		Message: fmt.Sprintf("tenant '%s' not found", tenantID),
	}
}

// NewBuildNotFound creates a BUILD_NOT_FOUND error with build ID context.
func NewBuildNotFound(buildID string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "BUILD_NOT_FOUND",
		Message: fmt.Sprintf("build '%s' not found", buildID),
	}
}

// NewReleaseNotFound creates a RELEASE_NOT_FOUND error with release ID context.
func NewReleaseNotFound(releaseID string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "RELEASE_NOT_FOUND",
		Message: fmt.Sprintf("release '%s' not found", releaseID),
	}
}

// NewReleaseImageNotRecorded creates a RELEASE_IMAGE_NOT_RECORDED error naming
// the release and the app whose image is unknown.
func NewReleaseImageNotRecorded(releaseID, app string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: ErrReleaseImageNotRecorded.Code,
		Message: fmt.Sprintf("Release '%s' did not record which image its app '%s' runs, so it cannot be started again and nothing was changed. "+
			"Deploy the version you want, or choose another release.", releaseID, app),
	}
}

// NewProjectNotFound creates a PROJECT_NOT_FOUND error with project name context.
func NewProjectNotFound(name string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "PROJECT_NOT_FOUND",
		Message: fmt.Sprintf("project '%s' not found", name),
	}
}

// NewProjectDeletionNotFound creates a PROJECT_DELETION_NOT_FOUND error: no deletion with
// that id belongs to the caller's team.
func NewProjectDeletionNotFound(id string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "PROJECT_DELETION_NOT_FOUND",
		Message: fmt.Sprintf("project deletion '%s' not found", id),
	}
}

// NewDeployDependencyUnavailable refuses a deploy, rollback or promotion while a dependency
// of the deploy path does not answer (#1016). state is what the last check saw:
// auth_failed or unreachable.
func NewDeployDependencyUnavailable(dependency, state string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "DEPLOY_DEPENDENCY_UNAVAILABLE",
		Message: fmt.Sprintf("deploys are paused: %s is %s; the rest of the API works, try the deploy again once it answers",
			dependency, state),
	}
}

// NewEnvironmentNotFound creates an ENVIRONMENT_NOT_FOUND error with environment name context.
func NewEnvironmentNotFound(name string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "ENVIRONMENT_NOT_FOUND",
		Message: fmt.Sprintf("environment '%s' not found", name),
	}
}

// NewDomainNotFound creates a DOMAIN_NOT_FOUND error with domain context.
// CHG-2026-04-23-AUDIT-13: brings domains handler into parity with other
// NewXNotFound factories (uniform JSON shape {code, message}).
func NewDomainNotFound(domain string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "DOMAIN_NOT_FOUND",
		Message: fmt.Sprintf("domain '%s' not found", domain),
	}
}

// NewRepositoryNotLinked is returned by DELETE /projects/{name}/connect when
// the project has no linked repository to disconnect.
// CHG-2026-04-23-AUDIT-21: fixes silent-success anti-pattern — without this,
// the endpoint returned 200 OK even when there was nothing to disconnect,
// identical to the bug fixed in AUDIT-6 (team member remove) and AUDIT-12
// (environment delete).
func NewRepositoryNotLinked(project string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "REPOSITORY_NOT_LINKED",
		Message: fmt.Sprintf("no repository linked to project '%s'", project),
	}
}

// ErrForbidden is returned when an operation is not permitted.
var ErrForbidden = &LoopRuntimeError{
	Code:    "FORBIDDEN",
	Message: "this operation is not permitted",
}

// NewIdempotencyConflict creates an IDEMPOTENCY_CONFLICT error with key context.
func NewIdempotencyConflict(key string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code:    "IDEMPOTENCY_CONFLICT",
		Message: fmt.Sprintf("idempotency key '%s' was already used with a different request payload", key),
	}
}

// NewConcurrentActivation creates a CONCURRENT_ACTIVATION error returned
// when the partial unique index `idx_releases_active_unique` (migration
// 000022) rejects a second ACTIVE release for the same (tenant, project,
// environment) tuple. T5.1 CV-M-1 of plan
// 2026-06-01-p3-infra-observability-test-debt (closes infra-007 DoD
// "HTTP 409 CONCURRENT_ACTIVATION documented in CLI error mapping").
//
// Distinguished from DEPLOY_IN_PROGRESS (held by environment lock, race
// at the API boundary) because this fires at the convergence-loop
// activation step — two replicas attempting concurrent activation of
// different releases for the same env. The DB enforces at-most-one
// ACTIVE per env via the partial unique index; the second UPDATE hits
// SQLSTATE 23505. Operator interpretation: race between sync_completion
// callbacks; the loser retries on next reconcile tick (loop is idempotent).
func NewConcurrentActivation(projectID, env string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "CONCURRENT_ACTIVATION",
		Message: fmt.Sprintf(
			"another release activation is in progress for env '%s/%s'; retry on next convergence tick",
			projectID, env,
		),
	}
}

// NewPlanUpgradeRequired creates a PLAN_UPGRADE_REQUIRED error returned when
// a feature is gated to a higher plan tier than the tenant currently holds.
// J-20 Scale plan v1.1 T1.2 + EC-3 (KEDA scale-to-zero requires Pro+).
//
// Maps to HTTP 402 "Payment Required" per ADR D3 — surfaces an upgrade CTA
// in the CLI / dashboard. The wire body carries `{required_plan, current_plan,
// feature}` so consumers can render a contextual upgrade prompt.
//
// Distinguished from REPLICAS_EXCEED_PLAN and PROJECTS_EXCEED_PLAN, which also
// answer 402 (#253): PLAN_UPGRADE_REQUIRED means the feature itself is not
// available on this tier, not that a numeric cap was exceeded.
func NewPlanUpgradeRequired(required, current, feature string) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "PLAN_UPGRADE_REQUIRED",
		Message: fmt.Sprintf(
			"%s requires the %s plan or higher (your current plan is %s). Upgrade at https://getloopscale.com/pricing.",
			feature, displayPlanName(required), displayPlanName(current),
		),
	}
}

// NewHPATargetBoundsViolated creates an HPA_TARGET_OUT_OF_BOUNDS error
// returned when a Horizontal Pod Autoscaler target falls outside the
// permitted range. J-20 Scale plan v1.1 T1.3 + EC-4.
//
// Maps to HTTP 400 (validation). Bounds are pinned to canonical Kubernetes
// recommendations: cpu_target ∈ [10,95], memory_target ∈ [10,90].
//
// `field` is the offending request key ("cpu_target" or "memory_target") so
// the dashboard can highlight the specific input. `min`/`max`/`got` echo the
// constants from pkg/enforcement.HPACPUTargetMin/Max + ...Memory equivalents.
func NewHPATargetBoundsViolated(field string, minBound, maxBound, got int) *LoopRuntimeError {
	return &LoopRuntimeError{
		Code: "HPA_TARGET_OUT_OF_BOUNDS",
		Message: fmt.Sprintf(
			"HPA %s must be between %d%% and %d%% (got %d%%). Targets below the minimum trigger autoscaling before the pod warms up; above the maximum leave no headroom for transient spikes.",
			field, minBound, maxBound, got,
		),
	}
}

// ErrBuildSubmitFailed is the canonical LoopRuntimeError for build-trigger failures
// that REACH the orchestrator (vs INTERNAL_ERROR which stays for unexpected
// failures outside the orchestrator's responsibility). Sprint 6 plan qa-
// sprint6-cleanup-2026-06-25 ADR D3 (closes loop-console#34) — distinct code
// so loop-runtime-cli + dashboards + telemetry can switch on it cleanly.
var ErrBuildSubmitFailed = &LoopRuntimeError{
	Code:    "BUILD_SUBMIT_FAILED",
	Message: "The build could not be triggered. Try again, or check `loopscale status` for details.",
}

// NewComposed returns an error with base's code whose message pairs an
// actionable summary with the underlying cause: "<summary>: <detail>".
//
// When detail carries nothing useful — empty, or reduced to redaction
// placeholders by the caller's scrubbing — the message falls back to
// "<summary>. Reference: <traceID>. Contact support if it persists." so the
// operator still has a handle on the server-side log without the cause
// leaking (Red Team loop-console#35). An empty summary (a reason no catalog
// names) uses base.Message and never the detail.
//
// The reason → summary catalogs live next to the reason enums that own them
// (api/internal/source PushBundleErrorReason, api/internal/builds
// SubmitBuildErrorReason), so an enum and its copy change together; this
// function is only the composition rule.
func NewComposed(base *LoopRuntimeError, summary, detail, traceID string) *LoopRuntimeError {
	if summary == "" {
		return &LoopRuntimeError{Code: base.Code, Message: appendTraceIDFallback(base.Message, traceID)}
	}
	return &LoopRuntimeError{Code: base.Code, Message: composeMessageWithTraceID(summary, detail, traceID)}
}

// Sprint 8 plan qa-sprint8-cleanup-2026-06-25 T1.1 — composition helpers.
// Closes the Red Team's #35 suggestion of separating client-facing
// (generic + trace-id) from server-side log (verbatim cause).
//
// The Sprint 5/6 composition won when detail was a benign verbatim cause
// (e.g., "connection refused", "quota exceeded"). The Sprint 7 #35 scrub
// extension correctly redacted internal terms — but for SOME inputs the
// scrub collapsed detail to `<orchestrator>: <op>` placeholders only,
// which leaks zero info but ALSO surfaces zero diagnostic. The trace-id
// fallback gives the operator a correlation handle to support without
// leaking implementation details.

// composeMessageWithTraceID is the canonical "<summary>: <verbatim detail>"
// composer that DOWNGRADES to "<summary>. Reference: <trace-id>." when the
// scrubbed detail is empty or fully reduced to placeholders. KISS: a single
// branch on isUsefulDetail.
func composeMessageWithTraceID(summary, detail, traceID string) string {
	if isUsefulDetail(detail) {
		return summary + ": " + detail
	}
	return appendTraceIDFallback(summary, traceID)
}

// appendTraceIDFallback adds "Reference: <trace-id>. Contact support if it
// persists." to an existing summary when traceID is non-empty; otherwise
// returns the summary unchanged (preserves Sprint 5/6 backward-compat for
// callers without a correlation ID).
func appendTraceIDFallback(summary, traceID string) string {
	if traceID == "" {
		return summary
	}
	if !strings.HasSuffix(summary, ".") {
		summary += "."
	}
	return summary + " Reference: " + traceID + ". Contact support if it persists."
}

// isUsefulDetail reports whether the scrubbed detail still carries
// actionable information for the operator. "Useful" means: ≥ 20 chars
// AND not exclusively `<...>` placeholders + whitespace + punctuation.
// Threshold 20 chosen empirically — shorter than "Source backend is
// unreachable: " (28 chars) but longer than "<orchestrator>" (14 chars)
// so the heuristic flips at the right boundary.
//
// The threshold and the placeholder stripper live here, with NewComposed, so
// every reason catalog composes the same way.
func isUsefulDetail(detail string) bool {
	if len(detail) < 20 {
		return false
	}
	// Strip placeholders + collapse whitespace; if what remains is empty
	// or punctuation-only, the detail is non-informative.
	stripped := placeholderRE.ReplaceAllString(detail, "")
	stripped = whitespaceRE.ReplaceAllString(stripped, " ")
	stripped = strings.Trim(stripped, " :;.,!?-")
	return len(stripped) >= 8
}

// ErrSecretsBackendUnavailable marks a failure of the encryption backend that
// secret writes depend on — issue #138.
//
// Before this sentinel, a backend that could not encrypt surfaced as the same
// generic INTERNAL_ERROR as a database outage or any other 5xx. `loopscale secret
// set` answered "Something went wrong" and nothing persisted, while `loop-runtime
// secret list` kept working (reads do not encrypt). The issue author had to
// GUESS the cause from which project happened to work — their report offers a
// hypothesis, not a diagnosis, because the API supplied nothing to diagnose.
//
// The message stays in product language deliberately (Rule 3): the operator
// learns that the secrets backend refused, not which vendor implements it.
// Naming the component here would leak an internal term into CLI output and
// would also go stale the moment the implementation changes.
//
// Wrap it — do not return it bare — so the underlying cause survives for the
// logs while `errors.Is` still matches at the HTTP boundary:
//
//	fmt.Errorf("secret_store: vault transit encrypt: %w", ErrSecretsBackendUnavailable)
//
// The 503 mapping lives in pkg/errors/http/mapping.go, not here — per ADR-0030
// the transport boundary owns status resolution (gate PKG-G15).
var ErrSecretsBackendUnavailable = &LoopRuntimeError{
	Code:    "SECRETS_BACKEND_UNAVAILABLE",
	Message: "The secrets backend is not available for this project right now, so the value was not saved. Nothing was partially written — retry, and if it persists ask an operator to check the secrets backend for this environment.",
}
