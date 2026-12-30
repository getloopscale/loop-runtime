// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package events

// FailureReason is the stable code every terminal failure event carries in its
// reason_code field, next to the free text in reason. A client branches on the
// code and shows the text: the text names the app, the probe and what it got, and
// changes with them, so no client can match on it.
//
// The set is closed. A code is never renamed or reused for another cause; a new
// cause gets a new code, and the CLI learns it before it is emitted (a code the CLI
// does not know is shown as the text alone).
type FailureReason string

const (
	// The release did not become healthy before its deadline, and no pod blamed the
	// app or the image.
	FailureSyncTimeout FailureReason = "SYNC_TIMEOUT"
	// A pod of the release failed its probe or crashed.
	FailureHealthProbe FailureReason = "HEALTH_PROBE_FAILED"
	// A pod of the release could not pull its image.
	FailureImagePull FailureReason = "IMAGE_PULL_FAILED"
	// A newer operation of the same environment replaced this one before it ended.
	FailureSuperseded FailureReason = "SUPERSEDED"
	// The built release could not be activated.
	FailureActivation FailureReason = "ACTIVATION_FAILED"
	// A secret of the environment did not reach the cell.
	FailureSecretSync FailureReason = "SECRET_SYNC_FAILED"
	// The release's manifests could not be delivered to the cell.
	FailureDelivery FailureReason = "DELIVERY_FAILED"
	// The release's manifests were prepared and never delivered before the deadline.
	FailureDeliveryTimeout FailureReason = "DELIVERY_TIMEOUT"
	// A release was ended by its deadline in a state no other code names.
	FailureReleaseTimeout FailureReason = "RELEASE_TIMEOUT"
	// Canary analysis failed.
	FailureAnalysis FailureReason = "ANALYSIS_FAILED"
	// The canary's pods did not become healthy.
	FailurePodUnhealthy FailureReason = "POD_UNHEALTHY"
	// A user or automation aborted the canary.
	FailureUserAborted FailureReason = "USER_ABORTED"
	// The canary did not progress before its deadline.
	FailureProgressDeadline FailureReason = "PROGRESS_DEADLINE_EXCEEDED"
	// The build's workflow reported a failure.
	FailureBuild FailureReason = "BUILD_FAILED"
	// The build did not finish before its deadline.
	FailureBuildTimeout FailureReason = "BUILD_TIMEOUT"
	// The build's source changed or was collected before the build was recorded.
	FailureSourceUnavailable FailureReason = "SOURCE_UNAVAILABLE"
	// The apps of the build could not be normalized.
	FailureAppSpecInvalid FailureReason = "APP_SPEC_INVALID"
	// The build's workflow could not be submitted or read back.
	FailureBuildSubmit FailureReason = "BUILD_SUBMIT_FAILED"
	// The build's workflow was lost: never submitted, or gone before it reported.
	FailureBuildLost FailureReason = "BUILD_LOST"
	// An image of the build is over the plan's size cap.
	FailureImageSize FailureReason = "IMAGE_SIZE_EXCEEDED"
	// The cell cannot fit what the release adds.
	FailureCellCapacity FailureReason = "CELL_CAPACITY_EXCEEDED"
	// The release's manifests could not be rendered.
	FailureManifest FailureReason = "MANIFEST_RENDER_FAILED"
	// The platform failed in a step no other code names: a read of its own records,
	// or the processing of a completed build.
	FailurePlatform FailureReason = "PLATFORM_ERROR"
	// A user cancelled the operation before it became ACTIVE.
	FailureCancelledByUser FailureReason = "CANCELLED_BY_USER"
	// The environment is recovering from a database restore and takes no deploy until its
	// cell was compared with the restored state. Deploy again once it serves.
	FailureEnvironmentRecovering FailureReason = "ENVIRONMENT_RECOVERING"
	// The deploy's operation already asked the environment for another release.
	FailureDeliveryConflict FailureReason = "DELIVERY_OPERATION_CONFLICT"
	// The environment was deleted before the operation became ACTIVE.
	FailureEnvironmentDeleted FailureReason = "ENVIRONMENT_DELETED"
)

// FailureReasons is every code, in a fixed order.
var FailureReasons = []FailureReason{
	FailureSyncTimeout, FailureHealthProbe, FailureImagePull, FailureSuperseded,
	FailureActivation, FailureSecretSync, FailureDelivery, FailureDeliveryTimeout,
	FailureReleaseTimeout, FailureAnalysis, FailurePodUnhealthy, FailureUserAborted,
	FailureProgressDeadline, FailureBuild, FailureBuildTimeout, FailureSourceUnavailable,
	FailureAppSpecInvalid, FailureBuildSubmit, FailureBuildLost, FailureImageSize,
	FailureCellCapacity, FailureManifest, FailurePlatform, FailureCancelledByUser,
	FailureEnvironmentRecovering, FailureDeliveryConflict,
	FailureEnvironmentDeleted,
}

// Valid reports whether r is one of FailureReasons.
func (r FailureReason) Valid() bool {
	for _, known := range FailureReasons {
		if r == known {
			return true
		}
	}
	return false
}

// DeployRefusalReasons are the codes of a build.failed that ends a deploy the delivery
// outbox refused: the build fails at the refusal, so that event is the deploy's failure.
var DeployRefusalReasons = []FailureReason{FailureEnvironmentRecovering, FailureDeliveryConflict, FailureEnvironmentDeleted}

// DeployFailure is why the deploy of a build failed: the text of its latest failure event
// and that event's reason_code, a value of FailureReason. Both are "" when none was
// recorded; Code is "" for an event written before events carried one.
type DeployFailure struct {
	Reason string
	Code   string
}

// DeployFailureEvents are the events that end a deploy as failed after its build
// succeeded: the stream closes on each, and deploy_error reads the latest.
var DeployFailureEvents = []string{
	"deploy.sync_failed",
	"deploy.delivery_failed",
	"deploy.git_push_failed",
	"deploy.failed",
}
