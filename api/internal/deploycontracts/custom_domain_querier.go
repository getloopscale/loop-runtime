// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"context"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// CustomDomainQuerier queries active custom domains for manifest rendering.
// MEET-2026-04-06-034 Block 0: both deploy and domain provisioner must include custom domains.
type CustomDomainQuerier interface {
	ListActiveByApp(ctx context.Context, tenantID, project, app, env string) ([]ports.CustomDomain, error)
}
