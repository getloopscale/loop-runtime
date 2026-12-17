// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"context"

	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// ImageSizeMetric is the plan_limits metric of the image size cap, in MiB.
const ImageSizeMetric = "image_size_mb"

// ValueChecker is the PlanLimiter call the cap makes.
type ValueChecker interface {
	CheckValue(ctx context.Context, tenantID, metric string, requested int) (enforcement.LimitResult, error)
}

// SizeCap holds the image a build pushed to the size cap of the tenant's plan.
type SizeCap struct {
	Registry    ECR
	Limits      ValueChecker
	RegistryURL string
	UpgradeURL  string
}

// Check measures the image.
func (c *SizeCap) Check(ctx context.Context, tenantID, projectID, app, digest string) (string, error) {
	return "", nil
}
