// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package tenantregistry gives loop-runtime-api the AWS credentials of one tenant: a session
// of the tenant-registry role tagged loopscale:tenant=<tenant>. That role's policy reaches
// only repositories under <prefix>/${aws:PrincipalTag/loopscale:tenant}/ and only creates or
// tags a repository with its own tenant's tag, so a session of tenant A cannot read, write,
// create or delete in tenant B's repositories, whatever the caller asks for
// (getloopscale/loop-runtime#1251, infra-modules modules/security/tenant-registry-role).
package tenantregistry

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// TenantTagKey is the session tag the tenant-registry role's policy reads.
const TenantTagKey = "loopscale:tenant"

// renewBefore is how long before its expiry a cached session is replaced, so a call made
// with it never carries a credential that expires on the way.
const renewBefore = 5 * time.Minute

// STS bounds a role session's duration: 15 minutes to the role's maximum, 12 hours at most.
const (
	minSessionDuration = 15 * time.Minute
	maxSessionDuration = 12 * time.Hour
)

// tenantPattern is one path level of a tenant repository name, short enough for the role
// session name (64 characters, "tenant-" included).
var tenantPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const maxTenantLength = 64 - len("tenant-")

// AssumeRoleAPI is the STS call the package makes.
type AssumeRoleAPI interface {
	AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, opts ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// Sessions caches one session per tenant. Callers for the same tenant wait for one
// AssumeRole; callers for different tenants do not wait for each other.
type Sessions struct {
	sts      AssumeRoleAPI
	roleARN  string
	duration time.Duration
	now      func() time.Time

	mu      sync.Mutex
	tenants map[string]*tenantSession
}

type tenantSession struct {
	mu    sync.Mutex
	creds aws.Credentials
}

// NewSessions returns the cache for sessions of roleARN lasting duration.
func NewSessions(api AssumeRoleAPI, roleARN string, duration time.Duration) (*Sessions, error) {
	if roleARN == "" {
		return nil, fmt.Errorf("tenantregistry: the tenant-registry role ARN is empty")
	}
	if duration < minSessionDuration || duration > maxSessionDuration {
		return nil, fmt.Errorf("tenantregistry: session duration %s is outside what STS accepts (%s to %s)", duration, minSessionDuration, maxSessionDuration)
	}
	return &Sessions{sts: api, roleARN: roleARN, duration: duration, now: time.Now, tenants: map[string]*tenantSession{}}, nil
}

// Duration is how long a fresh session lasts.
func (s *Sessions) Duration() time.Duration { return s.duration }

// Credentials returns a session of tenant that stays valid for at least minRemaining (and
// renewBefore) from now, assuming a new one when the cached one would not.
func (s *Sessions) Credentials(ctx context.Context, tenant string, minRemaining time.Duration) (aws.Credentials, error) {
	if len(tenant) > maxTenantLength || !tenantPattern.MatchString(tenant) {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: tenant %q is not one path level of a repository name", tenant)
	}
	need := max(minRemaining, renewBefore)
	if need >= s.duration {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: a credential of tenant %s must last %s, longer than a session lasts (%s)", tenant, need, s.duration)
	}
	entry := s.entry(tenant)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.creds.HasKeys() && entry.creds.Expires.Sub(s.now()) > need {
		metrics.TenantRegistrySessions.WithLabelValues("cached").Inc()
		return entry.creds, nil
	}
	creds, err := s.assume(ctx, tenant)
	if err != nil {
		metrics.TenantRegistrySessions.WithLabelValues("failed").Inc()
		return aws.Credentials{}, err
	}
	metrics.TenantRegistrySessions.WithLabelValues("assumed").Inc()
	entry.creds = creds
	return creds, nil
}

// Provider is the credentials provider of tenant's session, for an AWS SDK client.
func (s *Sessions) Provider(tenant string) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return s.Credentials(ctx, tenant, 0)
	})
}

func (s *Sessions) entry(tenant string) *tenantSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.tenants[tenant]
	if !ok {
		entry = &tenantSession{}
		s.tenants[tenant] = entry
	}
	return entry
}

func (s *Sessions) assume(ctx context.Context, tenant string) (aws.Credentials, error) {
	out, err := s.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(s.roleARN),
		RoleSessionName: aws.String("tenant-" + tenant),
		DurationSeconds: aws.Int32(int32(s.duration / time.Second)),
		Tags:            []ststypes.Tag{{Key: aws.String(TenantTagKey), Value: aws.String(tenant)}},
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: assume %s for tenant %s: %w", s.roleARN, tenant, err)
	}
	c := out.Credentials
	if c == nil || c.Expiration == nil {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: STS returned no credentials for tenant %s", tenant)
	}
	return aws.Credentials{
		AccessKeyID:     aws.ToString(c.AccessKeyId),
		SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken:    aws.ToString(c.SessionToken),
		Source:          "tenantregistry",
		CanExpire:       true,
		Expires:         *c.Expiration,
	}, nil
}
