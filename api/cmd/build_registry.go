// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/sts"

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
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration for the tenant registry: %w", err)
	}
	stsClient := sts.NewFromConfig(awsCfg)
	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, fmt.Errorf("read the API's AWS account: %w", err)
	}
	sessions, err := tenantregistry.NewSessions(stsClient, cfg.TenantRegistryRoleARN, time.Duration(cfg.TenantRegistrySessionSeconds)*time.Second)
	if err != nil {
		return nil, err
	}
	clientFor := func(creds aws.CredentialsProvider) *ecr.Client {
		return ecr.NewFromConfig(awsCfg, func(o *ecr.Options) { o.Credentials = creds })
	}
	return tenantregistry.ECRBuildRegistry{
		Repositories: &tenantregistry.Repositories{
			Registry:  registry,
			ClientFor: func(tenant string) tenantregistry.RepositoryAPI { return clientFor(sessions.Provider(tenant)) },
			Lifecycle: tenantregistry.Lifecycle{
				UntaggedExpireDays: cfg.TenantRegistryUntaggedExpireDays,
				KeepTaggedCount:    cfg.TenantRegistryKeepTaggedCount,
			},
			KMSKeyARN: cfg.TenantRegistryKMSKeyARN,
			Account:   aws.ToString(identity.Account),
			Region:    awsCfg.Region,
		},
		Push: &tenantregistry.PushCredentials{
			Sessions:     sessions,
			RegistryHost: registry.Host,
			TokenAPIFor: func(creds aws.Credentials) tenantregistry.TokenAPI {
				return clientFor(credentials.StaticCredentialsProvider{Value: creds})
			},
		},
	}, nil
}
