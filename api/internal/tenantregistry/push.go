// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/getloopscale/loop-runtime/api/internal/buildlimits"
)

// TokenAPI is the ECR call that mints a registry token.
type TokenAPI interface {
	GetAuthorizationToken(ctx context.Context, in *ecr.GetAuthorizationTokenInput, opts ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
}

// PushCredentials mints the credential one build pushes and pulls its tenant's images with:
// a registry token of a session of the build's tenant. ECR decides every request made with
// it against that session's policy, so a build of tenant A cannot write tenant B's images.
// The token lives in the build's own Secret and only in the BuildKit container; leaked, it
// reaches only its tenant's repositories, the same reach as the build itself.
type PushCredentials struct {
	Sessions *Sessions
	// RegistryHost is the host the BuildKit config names (REGISTRY_URL without its prefix).
	RegistryHost string
	// TokenAPIFor returns an ECR client that signs with creds.
	TokenAPIFor func(creds aws.Credentials) TokenAPI
	now         func() time.Time
}

// Mint returns the BuildKit registry config for tenant's build and when its token expires.
// The token must outlast the image step's deadline and the credential margin, or the build
// is refused before it starts.
func (p *PushCredentials) Mint(ctx context.Context, tenant string) ([]byte, time.Time, error) {
	need := buildlimits.StepDeadline + buildlimits.CredentialMargin
	creds, err := p.Sessions.Credentials(ctx, tenant, need)
	if err != nil {
		return nil, time.Time{}, err
	}
	out, err := p.TokenAPIFor(creds).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("tenantregistry: mint the registry token of tenant %s: %w", tenant, err)
	}
	if len(out.AuthorizationData) == 0 || aws.ToString(out.AuthorizationData[0].AuthorizationToken) == "" || out.AuthorizationData[0].ExpiresAt == nil {
		return nil, time.Time{}, fmt.Errorf("tenantregistry: ECR returned no registry token for tenant %s", tenant)
	}
	data := out.AuthorizationData[0]
	expires := *data.ExpiresAt
	if left := expires.Sub(p.clock()); left < need {
		return nil, time.Time{}, fmt.Errorf("tenantregistry: the registry token of tenant %s expires in %s, before the build's deadline (%s) and margin (%s)",
			tenant, left.Round(time.Second), buildlimits.StepDeadline, buildlimits.CredentialMargin)
	}
	// The token is base64("AWS:<password>"), the form a Docker config's auth takes.
	config, err := json.Marshal(map[string]map[string]map[string]string{
		"auths": {p.RegistryHost: {"auth": aws.ToString(data.AuthorizationToken)}},
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return config, expires, nil
}

func (p *PushCredentials) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}
