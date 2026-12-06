// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ErrMalformedToken is returned for an ECR answer without a usable credential. Its message
// never includes the token.
var ErrMalformedToken = errors.New("malformed ECR authorization data")

// Token is a registry credential and the endpoint it is valid for.
type Token struct {
	Username      string
	Password      string
	ProxyEndpoint string
	ExpiresAt     time.Time
}

// TokenFromAuthorizationData decodes ECR's `base64(user:password)` answer.
func TokenFromAuthorizationData(data ecrtypes.AuthorizationData) (Token, error) {
	if data.AuthorizationToken == nil || data.ProxyEndpoint == nil || *data.ProxyEndpoint == "" || data.ExpiresAt == nil {
		return Token{}, errors.Join(ErrMalformedToken, errors.New("token, proxy endpoint or expiry missing"))
	}
	decoded, err := base64.StdEncoding.DecodeString(*data.AuthorizationToken)
	if err != nil {
		return Token{}, errors.Join(ErrMalformedToken, errors.New("token is not base64"))
	}
	user, password, ok := strings.Cut(string(decoded), ":")
	if !ok || user == "" || password == "" {
		return Token{}, errors.Join(ErrMalformedToken, errors.New("token is not user:password"))
	}
	return Token{Username: user, Password: password, ProxyEndpoint: *data.ProxyEndpoint, ExpiresAt: *data.ExpiresAt}, nil
}

// SecretSpec names where a token goes and who it was minted for.
type SecretSpec struct {
	Namespace string
	Name      string
	Tenant    string
	// RegistryHost is the host the tenant images are referenced by. Empty means the proxy
	// endpoint's host is that host.
	RegistryHost string
}

type dockerAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

type dockerConfig struct {
	Auths map[string]dockerAuth `json:"auths"`
}

// BuildSecret is the kubernetes.io/dockerconfigjson Secret for token. The keychain matches
// an image's registry host against the keys of "auths": the proxy endpoint without its
// scheme, and RegistryHost when it differs (the AWS emulator names its endpoint by an
// address a pod cannot reach).
func BuildSecret(spec SecretSpec, token Token, mintedAt time.Time) *corev1.Secret {
	entry := dockerAuth{
		Username: token.Username,
		Password: token.Password,
		Auth:     base64.StdEncoding.EncodeToString([]byte(token.Username + ":" + token.Password)),
	}
	config := dockerConfig{Auths: map[string]dockerAuth{}}
	endpointHost := strings.TrimPrefix(strings.TrimPrefix(token.ProxyEndpoint, "https://"), "http://")
	config.Auths[endpointHost] = entry
	if spec.RegistryHost != "" {
		config.Auths[spec.RegistryHost] = entry
	}
	// Marshalling a map of strings cannot fail.
	raw, _ := json.Marshal(config)

	refreshAt := mintedAt.Add(RefreshInterval(mintedAt, token.ExpiresAt))
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: spec.Namespace,
			Name:      spec.Name,
			Labels: map[string]string{
				LabelManagedBy: ManagerName,
				LabelTenant:    spec.Tenant,
			},
			Annotations: map[string]string{
				AnnotationRefreshAt: refreshAt.UTC().Format(time.RFC3339),
				AnnotationExpiresAt: token.ExpiresAt.UTC().Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: raw},
	}
}
