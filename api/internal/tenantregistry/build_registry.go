// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"errors"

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
