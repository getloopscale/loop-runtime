// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// sessionDurationSeconds is the shortest session STS grants. The session credentials sign
// one GetAuthorizationToken call and are dropped; the registry token outlives them.
const sessionDurationSeconds = 900

// maxSessionName is STS's limit on RoleSessionName.
const maxSessionName = 64

// STSClient is the part of the STS API the minter calls.
type STSClient interface {
	AssumeRoleWithWebIdentity(context.Context, *sts.AssumeRoleWithWebIdentityInput, ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error)
}

// ECRClient is the part of the ECR API the minter calls.
type ECRClient interface {
	GetAuthorizationToken(context.Context, *ecr.GetAuthorizationTokenInput, ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
}

// Minter turns the cell's IRSA identity into one tenant's registry token.
type Minter struct {
	STS STSClient
	// NewECR builds an ECR client that signs with the given session credentials.
	NewECR func(aws.Credentials) ECRClient
	// RoleARN is the cell's registry-token role (AWS_ROLE_ARN under IRSA).
	RoleARN string
	Scope   Scope
	// WebIdentityToken reads the projected service account token. It is read on every
	// mint because the kubelet rotates the file.
	WebIdentityToken func() (string, error)
}

// Mint assumes the registry role with the tenant's session policy and asks ECR for a token
// with the resulting credentials. The tenant is validated before any call.
func (m *Minter) Mint(ctx context.Context, tenant string) (Token, error) {
	policy, err := m.Scope.SessionPolicy(tenant)
	if err != nil {
		return Token{}, err
	}
	identity, err := m.WebIdentityToken()
	if err != nil {
		return Token{}, fmt.Errorf("read web identity token: %w", err)
	}
	sessionName := "registry-token-" + tenant
	if len(sessionName) > maxSessionName {
		sessionName = sessionName[:maxSessionName]
	}
	assumed, err := m.STS.AssumeRoleWithWebIdentity(ctx, &sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(m.RoleARN),
		RoleSessionName:  aws.String(sessionName),
		WebIdentityToken: aws.String(identity),
		Policy:           aws.String(policy),
		DurationSeconds:  aws.Int32(sessionDurationSeconds),
	})
	if err != nil {
		return Token{}, fmt.Errorf("assume %s for tenant %s: %w", m.RoleARN, tenant, err)
	}
	if assumed.Credentials == nil {
		return Token{}, fmt.Errorf("assume %s for tenant %s: STS returned no credentials", m.RoleARN, tenant)
	}
	creds := aws.Credentials{
		AccessKeyID:     aws.ToString(assumed.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(assumed.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(assumed.Credentials.SessionToken),
		Source:          "registry-token-minter",
	}
	if assumed.Credentials.Expiration != nil {
		creds.CanExpire = true
		creds.Expires = *assumed.Credentials.Expiration
	}
	out, err := m.NewECR(creds).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return Token{}, fmt.Errorf("get ECR authorization token for tenant %s: %w", tenant, err)
	}
	if len(out.AuthorizationData) == 0 {
		return Token{}, fmt.Errorf("get ECR authorization token for tenant %s: %w", tenant,
			errors.Join(ErrMalformedToken, errors.New("no authorization data")))
	}
	token, err := TokenFromAuthorizationData(out.AuthorizationData[0])
	if err != nil {
		return Token{}, fmt.Errorf("get ECR authorization token for tenant %s: %w", tenant, err)
	}
	return token, nil
}
