// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package watchdog is the child half of envtestguard: the process that kills
// a test run's processes once the test binary is gone.
//
// The test binary re-executes itself with ModeArg as its first argument and
// TokenVar set. This package's init sees both, runs the watchdog and exits
// before any test code runs. It imports only the standard library and x/sys,
// so its init runs ahead of the Kubernetes packages linked into the binary.
package watchdog

// ModeArg, as the first argument, selects the watchdog. A token variable
// inherited by accident is not enough to take a test binary over.
const ModeArg = "envtestguard-watchdog"

// TokenVar carries the run token to the watchdog process.
const TokenVar = "ENVTESTGUARD_WATCHDOG_TOKEN"

// MarkerVar is set to the run token in the test binary's environment before
// any envtest process starts, so every process the run starts inherits it.
const MarkerVar = "ENVTESTGUARD_RUN"

// PipeFD is the descriptor on which the watchdog finds the read end of the
// pipe whose write end only the test binary holds.
const PipeFD = 3

// StatusFD is the descriptor on which the watchdog reports, once, that it is
// ready ("ready") or why it cannot guard the run.
const StatusFD = 4

// ReadyLine is what the watchdog writes on StatusFD once it is guarding.
const ReadyLine = "ready"

// DescriptorName names the memfd the test binary holds without close-on-exec.
// Every process it starts inherits that descriptor from the moment it exists,
// before its environment shows the marker (the environment is the test
// binary's until exec, and empty during exec).
func DescriptorName(token string) string {
	return "envtestguard-" + token
}
