// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// allowingBuildRegistry ensures every repository and mints one fixed credential: the
// tests that use it are about other parts of a submission.
type allowingBuildRegistry struct{}

func (allowingBuildRegistry) EnsureRepository(context.Context, string, naming.ProjectRef, string) error {
	return nil
}

func (allowingBuildRegistry) PushCredential(context.Context, string) ([]byte, error) {
	return []byte(`{"auths":{}}`), nil
}
