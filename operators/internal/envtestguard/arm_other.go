// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build !linux

package envtestguard

import (
	"fmt"
	"runtime"
)

func arm() error {
	return fmt.Errorf("envtestguard: %s is not supported: the watchdog finds a run's processes through /proc and pidfds, which only Linux has", runtime.GOOS)
}
