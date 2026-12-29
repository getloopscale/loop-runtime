// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// ECRBuildRegistry prepares an ECR tenant registry for a build: the repository is created
// and the push credential minted through sessions of the build's tenant.
type ECRBuildRegistry struct {
	Repositories *Repositories
	Push         *PushCredentials
}

// EnsureRepository creates, when missing, the repository of tenant's app in projectRef.
func (r ECRBuildRegistry) EnsureRepository(ctx context.Context, tenant string, projectRef naming.ProjectRef, app string) error {
	_, err := r.Repositories.Ensure(ctx, tenant, projectRef, app)
	return err
}

// PushCredential returns the BuildKit registry config with a token of tenant's session.
func (r ECRBuildRegistry) PushCredential(ctx context.Context, tenant string) ([]byte, error) {
	config, _, err := r.Push.Mint(ctx, tenant)
	return config, err
}

// CachePushedAt returns when the buildcache tag of tenant's app was last pushed, read through
// the tenant's session; found is false when the repository holds no such tag.
func (r ECRBuildRegistry) CachePushedAt(ctx context.Context, tenant string, projectRef naming.ProjectRef, app string) (time.Time, bool, error) {
	image, err := r.Repositories.Registry.Image(tenant, projectRef, app)
	if err != nil {
		return time.Time{}, false, err
	}
	name := image.Repository
	out, err := r.Repositories.ClientFor(tenant).DescribeImages(ctx, &ecr.DescribeImagesInput{
		RepositoryName: aws.String(name),
		ImageIds:       []ecrtypes.ImageIdentifier{{ImageTag: aws.String(naming.BuildCacheTag)}},
	})
	var missing *ecrtypes.ImageNotFoundException
	switch {
	case errors.As(err, &missing):
		return time.Time{}, false, nil
	case err != nil:
		return time.Time{}, false, fmt.Errorf("tenantregistry: read the cache tag of %s: %w", name, err)
	case len(out.ImageDetails) == 0 || out.ImageDetails[0].ImagePushedAt == nil:
		return time.Time{}, false, nil
	}
	return *out.ImageDetails[0].ImagePushedAt, true, nil
}

// StaticBuildRegistry serves a registry that is not ECR (the k3d development registry):
// it has no repositories to create, and every build gets the one config it was given.
type StaticBuildRegistry struct {
	Config []byte
}

// EnsureRepository does nothing: such a registry has no repository to create.
func (StaticBuildRegistry) EnsureRepository(context.Context, string, naming.ProjectRef, string) error {
	return nil
}

// PushCredential returns the configured registry config.
func (r StaticBuildRegistry) PushCredential(context.Context, string) ([]byte, error) {
	if len(r.Config) == 0 {
		return nil, errors.New("tenantregistry: the registry is not ECR and no build registry config is set (LOOP_RUNTIME_BUILD_REGISTRY_CONFIG)")
	}
	return r.Config, nil
}
