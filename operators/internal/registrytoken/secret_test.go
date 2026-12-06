// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	corev1 "k8s.io/api/core/v1"
)

func fakeAuthorizationData(user, password, endpoint string, expiresAt time.Time) ecrtypes.AuthorizationData {
	token := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	return ecrtypes.AuthorizationData{
		AuthorizationToken: &token,
		ProxyEndpoint:      &endpoint,
		ExpiresAt:          &expiresAt,
	}
}

func TestTokenFromAuthorizationData_SplitsTheBasicCredential(t *testing.T) {
	expires := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	got, err := TokenFromAuthorizationData(fakeAuthorizationData("AWS", "pa:ss", "https://123.dkr.ecr.us-east-1.amazonaws.com", expires))
	if err != nil {
		t.Fatalf("TokenFromAuthorizationData: %v", err)
	}
	want := Token{Username: "AWS", Password: "pa:ss", ProxyEndpoint: "https://123.dkr.ecr.us-east-1.amazonaws.com", ExpiresAt: expires}
	if got != want {
		t.Errorf("token = %+v, want %+v", got, want)
	}
}

func TestTokenFromAuthorizationData_RefusesAMalformedResponse(t *testing.T) {
	garbage := "not base64!"
	noColon := base64.StdEncoding.EncodeToString([]byte("AWSpassword"))
	endpoint := "https://r"
	expires := time.Now()
	for name, data := range map[string]ecrtypes.AuthorizationData{
		"no token":    {ProxyEndpoint: &endpoint, ExpiresAt: &expires},
		"not base64":  {AuthorizationToken: &garbage, ProxyEndpoint: &endpoint, ExpiresAt: &expires},
		"no colon":    {AuthorizationToken: &noColon, ProxyEndpoint: &endpoint, ExpiresAt: &expires},
		"no endpoint": fakeAuthorizationData("AWS", "p", "", expires),
		"no expiry":   {AuthorizationToken: &noColon, ProxyEndpoint: &endpoint},
	} {
		if _, err := TokenFromAuthorizationData(data); !errors.Is(err, ErrMalformedToken) {
			t.Errorf("%s: error = %v, want ErrMalformedToken", name, err)
		}
	}
}

// The policy-controller's keychain matches the image's registry host against the keys of
// "auths". The key is the proxy endpoint without its scheme, as the ExternalSecret template
// wrote it, and also the host images are referenced by when that differs (the emulator names
// its endpoint by an address pods cannot use).
func TestBuildSecret_IsADockerConfigForTheRegistryHost(t *testing.T) {
	minted := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	token := Token{Username: "AWS", Password: "secret-value", ProxyEndpoint: "https://localhost:9597", ExpiresAt: minted.Add(12 * time.Hour)}

	secret := BuildSecret(SecretSpec{
		Namespace:    "tn-a-staging",
		Name:         "tenant-registry-token",
		Tenant:       "tn-a",
		RegistryHost: "172.29.0.1:9597",
	}, token, minted)

	if secret.Namespace != "tn-a-staging" || secret.Name != "tenant-registry-token" {
		t.Errorf("secret = %s/%s, want tn-a-staging/tenant-registry-token", secret.Namespace, secret.Name)
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("type = %q, want %q", secret.Type, corev1.SecretTypeDockerConfigJson)
	}
	if secret.Labels[LabelManagedBy] != ManagerName {
		t.Errorf("label %s = %q, want %q", LabelManagedBy, secret.Labels[LabelManagedBy], ManagerName)
	}
	if secret.Labels[LabelTenant] != "tn-a" {
		t.Errorf("label %s = %q, want tn-a", LabelTenant, secret.Labels[LabelTenant])
	}
	if got := secret.Annotations[AnnotationRefreshAt]; got != "2026-12-06T06:00:00Z" {
		t.Errorf("refresh-at = %q, want 6h after minting", got)
	}
	if got := secret.Annotations[AnnotationExpiresAt]; got != "2026-12-06T12:00:00Z" {
		t.Errorf("expires-at = %q, want the token's expiry", got)
	}

	var config struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &config); err != nil {
		t.Fatalf(".dockerconfigjson is not JSON: %v", err)
	}
	if len(config.Auths) != 2 {
		t.Errorf("auths has %d hosts, want the proxy endpoint and the registry host", len(config.Auths))
	}
	for _, host := range []string{"localhost:9597", "172.29.0.1:9597"} {
		entry, ok := config.Auths[host]
		if !ok {
			t.Errorf("auths has no entry for %s", host)
			continue
		}
		if entry.Username != "AWS" || entry.Password != "secret-value" {
			t.Errorf("auths[%s] = %s/%s, want the token's credential", host, entry.Username, entry.Password)
		}
		if entry.Auth != base64.StdEncoding.EncodeToString([]byte("AWS:secret-value")) {
			t.Errorf("auths[%s].auth is not base64(username:password)", host)
		}
	}
}

func TestBuildSecret_OneHostWhenTheEndpointIsTheRegistry(t *testing.T) {
	minted := time.Now()
	token := Token{Username: "AWS", Password: "p", ProxyEndpoint: "https://123.dkr.ecr.us-east-1.amazonaws.com", ExpiresAt: minted.Add(12 * time.Hour)}
	secret := BuildSecret(SecretSpec{Namespace: "ns", Name: "n", Tenant: "tn-a", RegistryHost: "123.dkr.ecr.us-east-1.amazonaws.com"}, token, minted)
	var config struct {
		Auths map[string]any `json:"auths"`
	}
	if err := json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &config); err != nil {
		t.Fatalf(".dockerconfigjson is not JSON: %v", err)
	}
	if _, ok := config.Auths["123.dkr.ecr.us-east-1.amazonaws.com"]; !ok || len(config.Auths) != 1 {
		t.Errorf("auths = %v, want only the registry host", config.Auths)
	}
}
