// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

const testRoleARN = "arn:aws:iam::000000000000:role/loop-runtime-staging-cell-0-registry-token"

// fakeSTS answers AssumeRoleWithWebIdentity with fixed credentials and keeps every request.
type fakeSTS struct {
	calls []*sts.AssumeRoleWithWebIdentityInput
	err   error
}

func (f *fakeSTS) AssumeRoleWithWebIdentity(_ context.Context, in *sts.AssumeRoleWithWebIdentityInput, _ ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	f.calls = append(f.calls, in)
	if f.err != nil {
		return nil, f.err
	}
	expires := time.Now().Add(15 * time.Minute)
	return &sts.AssumeRoleWithWebIdentityOutput{Credentials: &ststypes.Credentials{
		AccessKeyId:     aws.String("ASIA" + aws.ToString(in.RoleSessionName)),
		SecretAccessKey: aws.String("session-secret"),
		SessionToken:    aws.String("session-token"),
		Expiration:      &expires,
	}}, nil
}

// fakeECR answers GetAuthorizationToken with a token for password and keeps the
// credentials each client was built with.
type fakeECR struct {
	password  string
	endpoint  string
	lifetime  time.Duration
	now       func() time.Time
	err       error
	credsSeen []aws.Credentials
}

func (f *fakeECR) factory(creds aws.Credentials) ECRClient {
	f.credsSeen = append(f.credsSeen, creds)
	return fakeECRClient{f}
}

type fakeECRClient struct{ f *fakeECR }

func (c fakeECRClient) GetAuthorizationToken(context.Context, *ecr.GetAuthorizationTokenInput, ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	if c.f.err != nil {
		return nil, c.f.err
	}
	data := fakeAuthorizationData("AWS", c.f.password, c.f.endpoint, c.f.now().Add(c.f.lifetime))
	return &ecr.GetAuthorizationTokenOutput{AuthorizationData: []ecrtypes.AuthorizationData{data}}, nil
}
