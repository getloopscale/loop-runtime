// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import "io"

// SetExtractReader replaces the reader Unpack extracts from until the returned
// function restores it.
func SetExtractReader(wrap func(io.Reader) io.Reader) (restore func()) {
	old := extractReader
	extractReader = wrap
	return func() { extractReader = old }
}
