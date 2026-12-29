// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package buildlimits holds the time limits of a build that other parts of the API must
// agree with: the image step's deadline, and the margin a push credential is minted with
// beyond it.
package buildlimits

import "time"

// StepDeadline is the image step's activeDeadlineSeconds: BuildKit builds and pushes within
// it, or the step is killed. The DB reaper is aligned with it.
const StepDeadline = 30 * time.Minute

// CredentialMargin is how much longer than StepDeadline a build's push credential must stay
// valid when it is minted: the time between minting and the step starting (queue, image
// pull, pod start) and the export of the build cache after the push.
const CredentialMargin = 10 * time.Minute
