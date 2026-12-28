// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

// DeliveryRepairOutcome is what the delivery repair sweep did with one environment
// (migration 000135, formal/delivery/RepairSweep.tla).
type DeliveryRepairOutcome string

const (
	// DeliveryRepairRedelivered: the apply command of the environment's current key is
	// pending again, because the cell reported the release missing (Reason RELEASE_MISSING)
	// or a status of another UID than the one acknowledged (UID_DIVERGED).
	DeliveryRepairRedelivered DeliveryRepairOutcome = "redelivered"
	// DeliveryRepairNeedsNewRevision: the agent failed or blocked the current key's command
	// for good (COMMAND_FAILED, COMMAND_BLOCKED), or a restore superseded it before the
	// cell had it (COMMAND_SUPERSEDED). Issuing it again cannot help, or is not the
	// sweep's to do.
	DeliveryRepairNeedsNewRevision DeliveryRepairOutcome = "needs_new_revision"
	// DeliveryRepairNeedsCompensation: the cell lost or replaced the release of a revision
	// whose operation ended failed or cancelled (OPERATION_FAILED, OPERATION_CANCELLED),
	// whose content must not run again, or the cell holds a release UID the API retired
	// (UID_RETIRED). Bringing the cell back is the compensation's (#1464).
	DeliveryRepairNeedsCompensation DeliveryRepairOutcome = "needs_compensation"
	// DeliveryRepairNothing: no repair is due.
	DeliveryRepairNothing DeliveryRepairOutcome = "nothing"
)

// DeliveryRepair is the outcome of one repair call, with the key it looked at (0, 0 for
// nothing).
type DeliveryRepair struct {
	Outcome        DeliveryRepairOutcome
	Reason         string
	PlacementEpoch int64
	Revision       int64
}
