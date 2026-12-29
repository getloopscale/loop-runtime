// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
)

// AWS holds the clients of an ECR tenant registry: the API's own (it lists the registry and
// assumes the tenant-registry role) and, per tenant, one on a session of that tenant.
type AWS struct {
	Config   aws.Config
	Sessions *Sessions
	Account  string
}

// NewAWSFromEnvironment loads the default AWS configuration (the pod's IRSA role, AWS_REGION,
// AWS_ENDPOINT_URL on staging) and the sessions of roleARN lasting sessionSeconds.
func NewAWSFromEnvironment(ctx context.Context, roleARN string, sessionSeconds int) (*AWS, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration for the tenant registry: %w", err)
	}
	stsClient := sts.NewFromConfig(cfg)
	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, fmt.Errorf("read the API's AWS account: %w", err)
	}
	sessions, err := NewSessions(stsClient, roleARN, time.Duration(sessionSeconds)*time.Second)
	if err != nil {
		return nil, err
	}
	return &AWS{Config: cfg, Sessions: sessions, Account: aws.ToString(identity.Account)}, nil
}

// Own is the ECR client of the API's own role.
func (a *AWS) Own() *ecr.Client { return ecr.NewFromConfig(a.Config) }

// Tenant is the ECR client of tenant's session.
func (a *AWS) Tenant(tenant string) *ecr.Client {
	return a.with(a.Sessions.Provider(tenant))
}

// ImageCheck is the image check (imagecheck.ECR) of tenant's session.
func (a *AWS) ImageCheck(tenant string) imagecheck.ECR { return imagecheck.ECR{API: a.Tenant(tenant)} }

// WithCredentials is an ECR client that signs with creds.
func (a *AWS) WithCredentials(creds aws.Credentials) *ecr.Client {
	return a.with(credentials.StaticCredentialsProvider{Value: creds})
}

func (a *AWS) with(provider aws.CredentialsProvider) *ecr.Client {
	return ecr.NewFromConfig(a.Config, func(o *ecr.Options) { o.Credentials = provider })
}
