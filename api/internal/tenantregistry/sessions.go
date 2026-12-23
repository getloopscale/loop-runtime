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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/naming"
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

// tenantPattern is one path level of a tenant repository name.
var tenantPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// maxSessionNameLength is the longest RoleSessionName STS accepts.
const maxSessionNameLength = 64

// sessionName is the RoleSessionName of tenant's sessions, which CloudTrail shows: the tenant
// itself, or, for a tenant id longer than STS accepts, its start and a hash of the whole id so
// two long tenants never share a name. Access rests on the session tag, never on the name.
func sessionName(tenant string) string {
	if len(tenant) <= maxSessionNameLength {
		return tenant
	}
	sum := sha256.Sum256([]byte(tenant))
	suffix := "-" + hex.EncodeToString(sum[:4])
	return tenant[:maxSessionNameLength-len(suffix)] + suffix
}

// AssumeRoleAPI is the STS call the package makes.
type AssumeRoleAPI = stscreds.AssumeRoleAPIClient

// Sessions gives each tenant sessions of the tenant-registry role tagged with it. The AWS
// SDK assumes the role (stscreds.AssumeRoleProvider, with the tenant as session tag) and
// caches the session (aws.CredentialsCache, renewed a window before it expires, one
// AssumeRole at a time per cache). There is one cache per tenant and per window, so callers
// of one tenant share its session and callers of different tenants never wait for each other.
type Sessions struct {
	sts      AssumeRoleAPI
	roleARN  string
	duration time.Duration
	now      func() time.Time

	mu     sync.Mutex
	caches map[cacheKey]*aws.CredentialsCache
}

type cacheKey struct {
	tenant string
	window time.Duration
}

// NewSessions returns the sessions of roleARN lasting duration.
func NewSessions(api AssumeRoleAPI, roleARN string, duration time.Duration) (*Sessions, error) {
	if roleARN == "" {
		return nil, fmt.Errorf("tenantregistry: the tenant-registry role ARN is empty")
	}
	if duration < minSessionDuration || duration > maxSessionDuration {
		return nil, fmt.Errorf("tenantregistry: session duration %s is outside what STS accepts (%s to %s)", duration, minSessionDuration, maxSessionDuration)
	}
	return &Sessions{sts: api, roleARN: roleARN, duration: duration, now: time.Now, caches: map[cacheKey]*aws.CredentialsCache{}}, nil
}

// Duration is how long a fresh session lasts.
func (s *Sessions) Duration() time.Duration { return s.duration }

// Credentials returns a session of tenant that stays valid for at least minRemaining (and
// renewBefore) from now. A cached session that would not is renewed; a fresh one that still
// would not is an error.
func (s *Sessions) Credentials(ctx context.Context, tenant string, minRemaining time.Duration) (aws.Credentials, error) {
	if len(tenant) > naming.MaxTenantIDLength || !tenantPattern.MatchString(tenant) {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: tenant %q is not one path level of a repository name", tenant)
	}
	need := max(minRemaining, renewBefore)
	if need >= s.duration {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: a credential of tenant %s must last %s, longer than a session lasts (%s)", tenant, need, s.duration)
	}
	creds, err := s.cache(tenant, need).Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: assume %s for tenant %s: %w", s.roleARN, tenant, err)
	}
	// The cache moves Expires earlier by its window (need); the session itself ends that much
	// later, and that is the time the caller gets.
	creds.Expires = creds.Expires.Add(need)
	if left := creds.Expires.Sub(s.now()); left < need {
		return aws.Credentials{}, fmt.Errorf("tenantregistry: the session of tenant %s expires in %s, before the %s it must last", tenant, left.Round(time.Second), need)
	}
	return creds, nil
}

// Provider is the credentials provider of tenant's session, for an AWS SDK client.
func (s *Sessions) Provider(tenant string) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return s.Credentials(ctx, tenant, 0)
	})
}

func (s *Sessions) cache(tenant string, window time.Duration) *aws.CredentialsCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := cacheKey{tenant: tenant, window: window}
	cache, ok := s.caches[key]
	if !ok {
		provider := stscreds.NewAssumeRoleProvider(s.sts, s.roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = sessionName(tenant)
			o.Duration = s.duration
			o.Tags = []ststypes.Tag{{Key: aws.String(TenantTagKey), Value: aws.String(tenant)}}
		})
		cache = aws.NewCredentialsCache(countingProvider{provider}, func(o *aws.CredentialsCacheOptions) {
			o.ExpiryWindow = window
		})
		s.caches[key] = cache
	}
	return cache
}

// countingProvider counts the sessions assumed and the assumes refused; the cache calls it
// only when it has no session that lasts.
type countingProvider struct {
	aws.CredentialsProvider
}

func (c countingProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	creds, err := c.CredentialsProvider.Retrieve(ctx)
	if err != nil {
		metrics.TenantRegistrySessions.WithLabelValues("failed").Inc()
		return creds, err
	}
	metrics.TenantRegistrySessions.WithLabelValues("assumed").Inc()
	return creds, nil
}
