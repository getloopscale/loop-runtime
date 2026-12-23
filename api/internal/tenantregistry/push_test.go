// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/buildlimits"
)

type fakeTokenAPI struct {
	creds   aws.Credentials
	expires time.Time
}

func (f *fakeTokenAPI) GetAuthorizationToken(_ context.Context, _ *ecr.GetAuthorizationTokenInput, _ ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	token := base64.StdEncoding.EncodeToString([]byte("AWS:password-of-" + f.creds.AccessKeyID))
	return &ecr.GetAuthorizationTokenOutput{AuthorizationData: []ecrtypes.AuthorizationData{{
		AuthorizationToken: aws.String(token), ExpiresAt: &f.expires,
	}}}, nil
}

func newPush(t *testing.T) (*PushCredentials, *fakeSTS, *clock, *fakeTokenAPI) {
	t.Helper()
	sessions, f, c := newSessions(t)
	api := &fakeTokenAPI{}
	p := &PushCredentials{
		Sessions:     sessions,
		RegistryHost: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		TokenAPIFor: func(creds aws.Credentials) TokenAPI {
			api.creds = creds
			// ECR's token lasts as long as the session that minted it.
			api.expires = creds.Expires
			return api
		},
		now: c.now,
	}
	return p, f, c, api
}

// A build's push credential is a registry token of the build's tenant's session, written
// as the BuildKit config for the registry host, and lasts through the build's deadline.
func TestMintWritesTheTenantsTokenForTheRegistryHost(t *testing.T) {
	p, _, c, _ := newPush(t)
	config, expires, err := p.Mint(context.Background(), "tn-a")
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil {
		t.Fatal(err)
	}
	auth, ok := parsed.Auths["123456789012.dkr.ecr.us-east-1.amazonaws.com"]
	if !ok || len(parsed.Auths) != 1 {
		t.Fatalf("auths = %v, want only the registry host", parsed.Auths)
	}
	decoded, _ := base64.StdEncoding.DecodeString(auth.Auth)
	if !strings.HasPrefix(string(decoded), "AWS:password-of-ASIA-tn-a-") {
		t.Errorf("the token is not tn-a's session's: %q", decoded)
	}
	if expires.Sub(c.now()) < buildlimits.StepDeadline+buildlimits.CredentialMargin {
		t.Errorf("the credential lasts %s, less than the deadline and the margin", expires.Sub(c.now()))
	}
}

// A token that would expire before the build's deadline and the margin is refused: the
// build fails at submission with the reason, not at its push.
func TestMintRefusesATokenThatExpiresDuringTheBuild(t *testing.T) {
	p, _, _, api := newPush(t)
	p.TokenAPIFor = func(creds aws.Credentials) TokenAPI {
		api.creds = creds
		api.expires = p.now().Add(20 * time.Minute)
		return api
	}
	_, _, err := p.Mint(context.Background(), "tn-a")
	if err == nil || !strings.Contains(err.Error(), "expires") {
		t.Errorf("err = %v, want a refusal of a token that expires during the build", err)
	}
}

// A session that would end during the build is not used for a push credential: when STS
// issues only shorter sessions, the build is refused.
func TestMintUsesASessionThatOutlastsTheBuild(t *testing.T) {
	p, f, _, _ := newPush(t)
	p.Sessions.now = time.Now
	p.now = time.Now
	if _, err := p.Sessions.Credentials(context.Background(), "tn-a", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Mint(context.Background(), "tn-a"); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 {
		t.Errorf("AssumeRole called %d times: the push credential reused a session minted with no minimum", f.calls.Load())
	}
	f.lifetime = 30 * time.Minute
	if _, _, err := p.Mint(context.Background(), "tn-b"); err == nil {
		t.Error("a push credential that ends during the build was minted")
	}
}
