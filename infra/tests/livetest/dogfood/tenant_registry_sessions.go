// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// The keys the tenant-registry role's policy reads, as the API sets them
// (api/internal/tenantregistry): the session tag of the tenant, and the owner tags a
// repository is created with.
const (
	TenantTagKey  = "loopscale:tenant"
	ProjectTagKey = "loopscale:project-id"
)

const (
	// apiServiceAccount is the service account the API runs as on core; its IRSA token is
	// what the API's AWS role trusts.
	apiServiceAccount = "loop-runtime-api"
	// irsaAudience is the audience of the IRSA token the API's pod is given.
	irsaAudience = "sts.amazonaws.com"
	// roleARNAnnotation names the AWS role of a service account (IRSA).
	roleARNAnnotation = "eks.amazonaws.com/role-arn"
)

// TenantRegistryAccess is what the API acts on the tenant registry with, read from the API
// as deployed: its AWS role, the tenant-registry role it assumes per tenant, the registry
// it pushes to and the key its repositories are encrypted with.
type TenantRegistryAccess struct {
	APIRoleARN            string
	TenantRegistryRoleARN string
	RegistryHost          string
	Prefix                string
	KMSKeyARN             string
	// SessionSeconds is the duration the API asks for each tenant session.
	SessionSeconds int32
}

// ParseTenantRegistryAccess reads the access from the API's ConfigMap data and the role ARN
// annotated on its service account. Anything missing is an error: the journey acts exactly
// as the deployed API does or not at all.
func ParseTenantRegistryAccess(config map[string]string, apiRoleARN string) (TenantRegistryAccess, error) {
	host, prefix, ok := strings.Cut(strings.TrimSuffix(config["REGISTRY_URL"], "/"), "/")
	switch {
	case config["LOOP_RUNTIME_TENANT_REGISTRY_ECR"] != "true":
		return TenantRegistryAccess{}, errors.New("the API's tenant registry is not ECR (LOOP_RUNTIME_TENANT_REGISTRY_ECR is not true)")
	case !ok || host == "" || prefix == "" || strings.Contains(prefix, "/"):
		return TenantRegistryAccess{}, fmt.Errorf("the API's REGISTRY_URL %q is not <host>/<prefix>", config["REGISTRY_URL"])
	case config["LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN"] == "":
		return TenantRegistryAccess{}, errors.New("the API has no LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN")
	case apiRoleARN == "":
		return TenantRegistryAccess{}, fmt.Errorf("the API's service account has no %s annotation", roleARNAnnotation)
	}
	session, err := strconv.ParseInt(config["LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS"], 10, 32)
	if err != nil || session <= 0 {
		return TenantRegistryAccess{}, fmt.Errorf("the API's LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS %q is not a number of seconds", config["LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS"])
	}
	return TenantRegistryAccess{
		APIRoleARN: apiRoleARN, TenantRegistryRoleARN: config["LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN"],
		RegistryHost: host, Prefix: prefix, KMSKeyARN: config["LOOP_RUNTIME_TENANT_REGISTRY_KMS_KEY_ARN"],
		SessionSeconds: int32(session),
	}, nil
}

// ReadTenantRegistryAccess reads the access of the API deployed on the core context.
func ReadTenantRegistryAccess(ctx context.Context, kubectl Kubectl, core string) (TenantRegistryAccess, error) {
	raw, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "configmap", apiServiceAccount, "-o", "jsonpath={.data}")
	if err != nil {
		return TenantRegistryAccess{}, fmt.Errorf("read the ConfigMap %s/%s on %s: %w", platformNamespace, apiServiceAccount, core, err)
	}
	var config map[string]string
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return TenantRegistryAccess{}, fmt.Errorf("the ConfigMap %s/%s is not a string map: %w", platformNamespace, apiServiceAccount, err)
	}
	role, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "serviceaccount", apiServiceAccount,
		"-o", `jsonpath={.metadata.annotations.eks\.amazonaws\.com/role-arn}`)
	if err != nil {
		return TenantRegistryAccess{}, fmt.Errorf("read the service account %s/%s on %s: %w", platformNamespace, apiServiceAccount, core, err)
	}
	return ParseTenantRegistryAccess(config, strings.TrimSpace(role))
}

// AssumeRoleAPI is the part of STS the journeys call.
type AssumeRoleAPI interface {
	AssumeRoleWithWebIdentity(ctx context.Context, in *sts.AssumeRoleWithWebIdentityInput, opts ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error)
	AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, opts ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// APISession is a session of the API's own AWS role, assumed as the API's pod assumes it:
// with a token of its service account for the IRSA audience, which the journey asks the core
// cluster for (a TokenRequest stores nothing).
func APISession(ctx context.Context, kubectl Kubectl, api AssumeRoleAPI, core string, access TenantRegistryAccess) (aws.Credentials, error) {
	token, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "create", "token", apiServiceAccount,
		"--audience", irsaAudience, "--duration", "10m")
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("a token of %s/%s on %s: %w", platformNamespace, apiServiceAccount, core, err)
	}
	out, err := api.AssumeRoleWithWebIdentity(ctx, &sts.AssumeRoleWithWebIdentityInput{
		RoleArn: aws.String(access.APIRoleARN), RoleSessionName: aws.String("validate-tenant-registry"),
		WebIdentityToken: aws.String(strings.TrimSpace(token)),
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("assume the API's role %s: %w", access.APIRoleARN, err)
	}
	return sessionCredentials(out.Credentials)
}

// TenantSession is a session of the tenant-registry role tagged with tenant, assumed with
// the API's credentials as the API assumes it.
func TenantSession(ctx context.Context, api AssumeRoleAPI, access TenantRegistryAccess, tenant string) (aws.Credentials, error) {
	out, err := api.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String(access.TenantRegistryRoleARN), RoleSessionName: aws.String(tenant),
		DurationSeconds: aws.Int32(access.SessionSeconds),
		Tags:            []ststypes.Tag{{Key: aws.String(TenantTagKey), Value: aws.String(tenant)}},
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("assume %s for tenant %s: %w", access.TenantRegistryRoleARN, tenant, err)
	}
	return sessionCredentials(out.Credentials)
}

func sessionCredentials(c *ststypes.Credentials) (aws.Credentials, error) {
	if c == nil || aws.ToString(c.AccessKeyId) == "" {
		return aws.Credentials{}, errors.New("STS answered no credentials")
	}
	return aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration),
	}, nil
}

// WithCredentials is cfg signing with creds.
func WithCredentials(cfg aws.Config, creds aws.Credentials) aws.Config {
	out := cfg.Copy()
	out.Credentials = credentials.StaticCredentialsProvider{Value: creds}
	return out
}

// CreateTenantRepositoryInput is the CreateRepository request the API sends for an app
// (tenantregistry.Repositories.Ensure), with the owner tags given.
func CreateTenantRepositoryInput(name, tenantTag, projectTag, kmsKeyARN string) *ecr.CreateRepositoryInput {
	encryption := &ecrtypes.EncryptionConfiguration{EncryptionType: ecrtypes.EncryptionTypeAes256}
	if kmsKeyARN != "" {
		encryption = &ecrtypes.EncryptionConfiguration{EncryptionType: ecrtypes.EncryptionTypeKms, KmsKey: aws.String(kmsKeyARN)}
	}
	return &ecr.CreateRepositoryInput{
		RepositoryName:     aws.String(name),
		ImageTagMutability: ecrtypes.ImageTagMutabilityImmutableWithExclusion,
		ImageTagMutabilityExclusionFilters: []ecrtypes.ImageTagMutabilityExclusionFilter{{
			Filter: aws.String(naming.BuildCacheTag), FilterType: ecrtypes.ImageTagMutabilityExclusionFilterTypeWildcard,
		}},
		ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{ScanOnPush: true},
		EncryptionConfiguration:    encryption,
		Tags: []ecrtypes.Tag{
			{Key: aws.String(TenantTagKey), Value: aws.String(tenantTag)},
			{Key: aws.String(ProjectTagKey), Value: aws.String(projectTag)},
		},
	}
}

// IsAccessDenied reports whether err is AWS's AccessDeniedException, the refusal of an IAM
// policy. Any other error, a missing repository included, is not.
func IsAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDeniedException"
}

// RegistryAuthorization is the Basic authorization the registry takes, from the ECR
// authorization token of the caller of api: what a build's push credential holds.
func RegistryAuthorization(ctx context.Context, api *ecr.Client) (string, error) {
	out, err := api.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return "", fmt.Errorf("get an ECR authorization token: %w", err)
	}
	if len(out.AuthorizationData) == 0 || aws.ToString(out.AuthorizationData[0].AuthorizationToken) == "" {
		return "", errors.New("ECR answered no authorization token")
	}
	return "Basic " + aws.ToString(out.AuthorizationData[0].AuthorizationToken), nil
}

// RegistryHTTPClient is an HTTP client that trusts the system's roots and, when the run sets
// AWS_CA_BUNDLE (the emulator's CA on staging), that bundle too, as the AWS SDK does.
func RegistryHTTPClient() (*http.Client, error) {
	bundle := os.Getenv("AWS_CA_BUNDLE")
	if bundle == "" {
		return &http.Client{}, nil
	}
	pem, err := os.ReadFile(bundle)
	if err != nil {
		return nil, fmt.Errorf("read AWS_CA_BUNDLE: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("AWS_CA_BUNDLE %s holds no PEM certificate", bundle)
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}, nil
}

// RegistryRefusal is a registry answer other than the one a push step expects, with the
// registry error code it gave (DENIED for a request the credential may not make).
type RegistryRefusal struct {
	Step   string
	Status int
	Code   string
	Body   string
}

func (r *RegistryRefusal) Error() string {
	return fmt.Sprintf("registry %s: HTTP %d %s: %s", r.Step, r.Status, r.Code, r.Body)
}

// IsRegistryDenied reports whether err is the registry's refusal of the credential (HTTP
// 403, code DENIED).
func IsRegistryDenied(err error) bool {
	var refusal *RegistryRefusal
	return errors.As(err, &refusal) && refusal.Status == http.StatusForbidden && refusal.Code == "DENIED"
}

// PushProbeImage pushes a one layer image to repository under tag through the registry API
// (OCI distribution), with authorization, as BuildKit pushes a build's image: each blob by a
// monolithic upload, then the manifest. It returns the manifest's digest.
func PushProbeImage(ctx context.Context, client *http.Client, host, repository, authorization, tag string) (string, error) {
	layer, err := probeLayer(tag)
	if err != nil {
		return "", err
	}
	layerDigest := digestOf(layer)
	config := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[%q]}}`, layerDigest))
	push := registryPush{client: client, base: "https://" + host + "/v2/" + repository, authorization: authorization}
	for _, blob := range [][]byte{layer, config} {
		if err := push.blob(ctx, blob); err != nil {
			return "", err
		}
	}
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}]}`,
		digestOf(config), len(config), layerDigest, len(layer)))
	resp, err := push.do(ctx, http.MethodPut, push.base+"/manifests/"+url.PathEscape(tag), "application/vnd.oci.image.manifest.v1+json", manifest)
	if err != nil {
		return "", err
	}
	if err := expect(resp, "put the manifest", http.StatusCreated); err != nil {
		return "", err
	}
	return digestOf(manifest), nil
}

// PullManifest reads the manifest of repository at reference through the registry API, with
// authorization, as a node pulls an image, and returns its digest.
func PullManifest(ctx context.Context, client *http.Client, host, repository, authorization, reference string) (string, error) {
	target := "https://" + host + "/v2/" + repository + "/manifests/" + url.PathEscape(reference)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", expect(resp, "get the manifest", http.StatusOK)
	}
	defer resp.Body.Close()
	manifest, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", target, err)
	}
	return digestOf(manifest), nil
}

type registryPush struct {
	client        *http.Client
	base          string
	authorization string
}

func (p registryPush) do(ctx context.Context, method, target, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", p.authorization)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, target, err)
	}
	return resp, nil
}

// blob uploads data: POST opens the upload, PUT to its location with the digest closes it.
func (p registryPush) blob(ctx context.Context, data []byte) error {
	resp, err := p.do(ctx, http.MethodPost, p.base+"/blobs/uploads/", "", nil)
	if err != nil {
		return err
	}
	location := resp.Header.Get("Location")
	if err := expect(resp, "open a blob upload", http.StatusAccepted); err != nil {
		return err
	}
	target, err := url.Parse(p.base)
	if err != nil {
		return err
	}
	if target, err = target.Parse(location); err != nil || location == "" {
		return fmt.Errorf("registry open a blob upload: the Location %q is not a URL", location)
	}
	query := target.Query()
	query.Set("digest", digestOf(data))
	target.RawQuery = query.Encode()
	resp, err = p.do(ctx, http.MethodPut, target.String(), "application/octet-stream", data)
	if err != nil {
		return err
	}
	return expect(resp, "close a blob upload", http.StatusCreated)
}

// expect closes resp, and refuses any status but want with the registry's error code.
func expect(resp *http.Response, step string, want int) error {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == want {
		return nil
	}
	var answer struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	code := ""
	if json.Unmarshal(raw, &answer) == nil && len(answer.Errors) > 0 {
		code = answer.Errors[0].Code
	}
	return &RegistryRefusal{Step: step, Status: resp.StatusCode, Code: code, Body: truncate(strings.TrimSpace(string(raw)), 300)}
}

// probeLayer is a tar holding one small file that names tag, so each push has its own layer.
func probeLayer(tag string) ([]byte, error) {
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	content := []byte("tenant registry journey " + tag + "\n")
	if err := tw.WriteHeader(&tar.Header{Name: "probe.txt", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
