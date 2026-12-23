// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

const roleARN = "arn:aws:iam::123456789012:role/loop-runtime-staging-tenant-registry"

// fakeSTS issues a session per AssumeRole whose access key names the tenant tag it was
// asked for, so a test can tell which tenant a credential belongs to. It counts calls and
// can hold every call until release is closed, to line concurrent callers up.
type fakeSTS struct {
	now func() time.Time
	// lifetime, when set, is how long the sessions it issues last instead of the asked duration.
	lifetime time.Duration
	calls    atomic.Int32
	release  chan struct{}
	fail     error
	mu       sync.Mutex
	inputs   []*sts.AssumeRoleInput
}

func (f *fakeSTS) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	n := f.calls.Add(1)
	f.mu.Lock()
	f.inputs = append(f.inputs, in)
	f.mu.Unlock()
	if f.release != nil {
		<-f.release
	}
	if f.fail != nil {
		return nil, f.fail
	}
	tenant := ""
	for _, tag := range in.Tags {
		if aws.ToString(tag.Key) == TenantTagKey {
			tenant = aws.ToString(tag.Value)
		}
	}
	lifetime := time.Duration(aws.ToInt32(in.DurationSeconds)) * time.Second
	if f.lifetime != 0 {
		lifetime = f.lifetime
	}
	// The SDK's credentials cache reads the wall clock, so a session expires in wall time.
	expires := time.Now().Add(lifetime)
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId:     aws.String("ASIA-" + tenant + "-" + string(rune('0'+n))),
		SecretAccessKey: aws.String("secret"),
		SessionToken:    aws.String("token"),
		Expiration:      &expires,
	}}, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newSessions(t *testing.T) (*Sessions, *fakeSTS, *clock) {
	t.Helper()
	c := &clock{t: time.Now()}
	f := &fakeSTS{now: c.now}
	s, err := NewSessions(f, roleARN, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.now = c.now
	return s, f, c
}

// A session is assumed with the tenant as its session tag, for the configured duration,
// with a session name that names the tenant, from the tenant-registry role.
func TestASessionCarriesTheTenantTag(t *testing.T) {
	s, f, _ := newSessions(t)
	if _, err := s.Credentials(context.Background(), "tn-0a1b2c3d4e5f6a7b", 0); err != nil {
		t.Fatal(err)
	}
	in := f.inputs[0]
	if aws.ToString(in.RoleArn) != roleARN || aws.ToInt32(in.DurationSeconds) != 3600 || aws.ToString(in.RoleSessionName) != "tn-0a1b2c3d4e5f6a7b" {
		t.Errorf("AssumeRole(role %q, duration %d, name %q)", aws.ToString(in.RoleArn), aws.ToInt32(in.DurationSeconds), aws.ToString(in.RoleSessionName))
	}
	if len(in.Tags) != 1 || aws.ToString(in.Tags[0].Key) != TenantTagKey || aws.ToString(in.Tags[0].Value) != "tn-0a1b2c3d4e5f6a7b" {
		t.Errorf("session tags = %+v, want only %s=tn-0a1b2c3d4e5f6a7b", in.Tags, TenantTagKey)
	}
}

// Many callers for one tenant at once share one AssumeRole, and callers for different
// tenants each get the session of their own tenant, never another's.
func TestConcurrentCallersShareTheirTenantsSessionOnly(t *testing.T) {
	s, f, _ := newSessions(t)
	f.release = make(chan struct{})
	tenants := []string{"tn-a", "tn-b", "tn-c"}
	var wg sync.WaitGroup
	errs := make(chan error, 90)
	for i := 0; i < 30; i++ {
		for _, tenant := range tenants {
			wg.Add(1)
			go func() {
				defer wg.Done()
				creds, err := s.Credentials(context.Background(), tenant, 0)
				if err != nil {
					errs <- err
					return
				}
				if !strings.HasPrefix(creds.AccessKeyID, "ASIA-"+tenant+"-") {
					errs <- errors.New("tenant " + tenant + " got the session " + creds.AccessKeyID)
				}
			}()
		}
	}
	// Let every caller reach the cache before any session is issued.
	time.Sleep(50 * time.Millisecond)
	close(f.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := f.calls.Load(); got != int32(len(tenants)) {
		t.Errorf("AssumeRole called %d times for %d tenants", got, len(tenants))
	}
}

// A session is renewed before it expires, not after.
func TestASessionIsRenewedBeforeItExpires(t *testing.T) {
	s, f, _ := newSessions(t)
	s.now = time.Now
	ctx := context.Background()
	f.lifetime = renewBefore + time.Second
	first, err := s.Credentials(ctx, "tn-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.Credentials(ctx, "tn-a", 0); again.AccessKeyID != first.AccessKeyID || f.calls.Load() != 1 {
		t.Fatalf("a session with more than %s left was renewed", renewBefore)
	}
	time.Sleep(1100 * time.Millisecond)
	f.lifetime = time.Hour
	renewed, err := s.Credentials(ctx, "tn-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.AccessKeyID == first.AccessKeyID || f.calls.Load() != 2 {
		t.Errorf("a session within %s of its expiry was not renewed", renewBefore)
	}
}

// A caller that needs the credential to last longer than the cached one does gets a fresh
// session; one that needs more than a fresh session lasts is refused.
func TestACallerNeedingMoreTimeGetsAFreshSessionOrAnError(t *testing.T) {
	s, f, _ := newSessions(t)
	s.now = time.Now
	ctx := context.Background()
	if _, err := s.Credentials(ctx, "tn-a", 0); err != nil {
		t.Fatal(err)
	}
	creds, err := s.Credentials(ctx, "tn-a", 45*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 || time.Until(creds.Expires) < 45*time.Minute {
		t.Errorf("calls = %d, credential lasts %s: want a fresh session lasting 45m", f.calls.Load(), time.Until(creds.Expires))
	}
	f.lifetime = 30 * time.Minute
	if _, err := s.Credentials(ctx, "tn-b", 45*time.Minute); err == nil {
		t.Error("a fresh session that lasts less than the caller needs was handed out")
	}
	if _, err := s.Credentials(ctx, "tn-a", 2*time.Hour); err == nil {
		t.Error("a credential that must outlast the session duration was issued")
	}
}

// A refused AssumeRole is an error naming the tenant, and nothing is cached: the next
// call asks STS again.
func TestAFailedAssumeIsNotCached(t *testing.T) {
	s, f, _ := newSessions(t)
	f.fail = errors.New("AccessDenied")
	_, err := s.Credentials(context.Background(), "tn-a", 0)
	if err == nil || !strings.Contains(err.Error(), "tn-a") {
		t.Fatalf("err = %v, want an error naming the tenant", err)
	}
	f.fail = nil
	if _, err := s.Credentials(context.Background(), "tn-a", 0); err != nil || f.calls.Load() != 2 {
		t.Errorf("after a failure: err %v, calls %d", err, f.calls.Load())
	}
}

// A tenant id that cannot be one path level of a repository name is refused before STS:
// the tag is what scopes the session.
func TestATenantThatIsNotOnePathLevelIsRefused(t *testing.T) {
	s, f, _ := newSessions(t)
	for _, tenant := range []string{"", "tn-a/tn-b", "TN-A", "tn-*", strings.Repeat("a", naming.MaxTenantIDLength+1)} {
		if _, err := s.Credentials(context.Background(), tenant, 0); err == nil {
			t.Errorf("tenant %q was given a session", tenant)
		}
	}
	if f.calls.Load() != 0 {
		t.Errorf("STS was asked %d times for invalid tenants", f.calls.Load())
	}
}

// The duration must be one STS accepts for a role session.
func TestNewSessionsRefusesADurationSTSRefuses(t *testing.T) {
	for _, d := range []time.Duration{0, 14 * time.Minute, 13 * time.Hour} {
		if _, err := NewSessions(&fakeSTS{}, roleARN, d); err == nil {
			t.Errorf("duration %s accepted", d)
		}
	}
	if _, err := NewSessions(&fakeSTS{}, "", time.Hour); err == nil {
		t.Error("an empty role ARN accepted")
	}
}

// Provider hands the AWS SDK the credentials of one tenant.
func TestProviderReturnsTheTenantsCredentials(t *testing.T) {
	s, _, _ := newSessions(t)
	creds, err := s.Provider("tn-b").Retrieve(context.Background())
	if err != nil || !strings.HasPrefix(creds.AccessKeyID, "ASIA-tn-b-") || !creds.CanExpire {
		t.Errorf("Provider(tn-b) = %+v, %v", creds, err)
	}
}
