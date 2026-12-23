// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/tenantregistry"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// newBuildRegistry builds what prepares the registry for each build. With an ECR tenant
// registry, repositories are created and push credentials minted through sessions of the
// tenant-registry role tagged with the build's tenant; the API's own role only assumes it.
// Any other registry gets the static config every build pushes with.
func newBuildRegistry(ctx context.Context, cfg config.Config) (builds.BuildRegistry, error) {
	if !cfg.TenantRegistryECR {
		if cfg.BuildRegistryConfig == "" {
			return nil, errors.New("LOOP_RUNTIME_BUILD_REGISTRY_CONFIG is required when the tenant registry is not ECR: builds push with it")
		}
		var docker struct {
			Auths map[string]json.RawMessage `json:"auths"`
		}
		if err := json.Unmarshal([]byte(cfg.BuildRegistryConfig), &docker); err != nil || docker.Auths == nil {
			return nil, errors.New(`LOOP_RUNTIME_BUILD_REGISTRY_CONFIG is not a Docker config.json: it must be a JSON object with an "auths" object`)
		}
		return tenantregistry.StaticBuildRegistry{Config: []byte(cfg.BuildRegistryConfig)}, nil
	}
	registry, err := naming.ParseTenantRegistry(cfg.RegistryURL)
	if err != nil {
		return nil, err
	}
	clients, err := tenantregistry.NewAWSFromEnvironment(ctx, cfg.TenantRegistryRoleARN, cfg.TenantRegistrySessionSeconds)
	if err != nil {
		return nil, err
	}
	return tenantregistry.ECRBuildRegistry{
		Repositories: &tenantregistry.Repositories{
			Registry:  registry,
			ClientFor: func(tenant string) tenantregistry.RepositoryAPI { return clients.Tenant(tenant) },
			Lifecycle: tenantregistry.Lifecycle{
				UntaggedExpireDays: cfg.TenantRegistryUntaggedExpireDays,
				KeepTaggedCount:    cfg.TenantRegistryKeepTaggedCount,
			},
			KMSKeyARN: cfg.TenantRegistryKMSKeyARN,
			Account:   clients.Account,
			Region:    clients.Config.Region,
		},
		Push: &tenantregistry.PushCredentials{
			Sessions:     clients.Sessions,
			RegistryHost: registry.Host,
			TokenAPIFor: func(creds aws.Credentials) tenantregistry.TokenAPI {
				return clients.WithCredentials(creds)
			},
		},
	}, nil
}
