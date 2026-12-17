// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	"github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// ImageSizeMetric is the plan_limits metric of the image size cap, in MiB of
// compressed layers as ECR reports them (migration 000080).
const ImageSizeMetric = "image_size_mb"

const mib = 1 << 20

// ValueChecker is the PlanLimiter call the cap makes.
type ValueChecker interface {
	CheckValue(ctx context.Context, tenantID, metric string, requested int) (enforcement.LimitResult, error)
}

// SizeCap holds the image a build pushed to the size cap of the tenant's plan (#681). A
// node pulls and unpacks the whole image on a cold start and keeps two versions during a
// rollout, so every plan has a finite cap, enterprise included.
type SizeCap struct {
	Registry    ECR
	Limits      ValueChecker
	RegistryURL string // REGISTRY_URL: "<host>/<repository prefix>"
	UpgradeURL  string // BILLING_UPGRADE_URL, named in the refusal
}

// Check measures the image of app at digest and compares it with the plan's cap. Under
// the cap it returns "". Over it, it deletes the image from the tenant repository and
// returns the refusal a person reads: the image's size, the cap and the plan. When the
// delete fails the refusal still stands and the delete error comes with it. An image that
// cannot be measured, or a cap that cannot be read, is an error with no refusal, and
// nothing is deleted.
func (c *SizeCap) Check(ctx context.Context, tenantID, projectID, app, digest string, reused bool) (string, error) {
	repository := repositoryName(c.RegistryURL, tenantID, projectID, app)
	size, err := c.Registry.ImageSize(ctx, repository, digest)
	if err != nil {
		return "", err
	}
	sizeMiB := int((size + mib - 1) / mib)
	result, err := c.Limits.CheckValue(ctx, tenantID, ImageSizeMetric, sizeMiB)
	if err != nil {
		return "", fmt.Errorf("read the image size cap of tenant %s: %w", tenantID, err)
	}
	if result.Allowed {
		return "", nil
	}
	refusal := fmt.Sprintf("The image of app %q is %s, over the %s image size limit of the %s plan. Make the image smaller (a .dockerignore, fewer dependencies, no build output the app does not run), or move to a larger plan. %s",
		app, gib(sizeMiB), gib(result.Limit), domain.PlanTier(result.Plan).DisplayName(), policy.UpgradeAdvice(c.UpgradeURL))
	if err := c.Registry.DeleteImage(ctx, repository, digest); err != nil {
		return refusal, errors.Join(errors.New("the image over the size cap could not be deleted"), err)
	}
	return refusal, nil
}

// gib writes a size in MiB as GiB with two decimals, the unit the caps are set in.
func gib(sizeMiB int) string {
	return fmt.Sprintf("%.2f GiB", float64(sizeMiB)/1024)
}
