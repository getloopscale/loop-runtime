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

// SetLockWait sets what Unpack calls when the workspace lock is held by
// another attempt, just before it waits for it, until the returned function
// restores it.
func SetLockWait(hook func()) (restore func()) {
	old := lockWait
	lockWait = hook
	return func() { lockWait = old }
}

// PrivateUnpackPrefix is the path prefix of the private directories Unpack
// extracts into for dest: a path that, followed by any suffix, names one.
func PrivateUnpackPrefix(dest string) string {
	return privateUnpackPath(dest)
}
