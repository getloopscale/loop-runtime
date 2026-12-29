// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// fakeRegistry answers the registry API's push requests for the repositories it accepts and
// refuses every request on the others with 403 DENIED, as ECR does for a credential whose
// policy does not cover a repository.
type fakeRegistry struct {
	authorization string
	allowed       string
	mu            sync.Mutex
	blobs         map[string][]byte
	manifests     map[string][]byte
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != f.authorization {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	if !strings.HasPrefix(path, f.allowed+"/") {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"requested access to the resource is denied"}]}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch rest := strings.TrimPrefix(path, f.allowed); {
	case r.Method == http.MethodPost && rest == "/blobs/uploads/":
		w.Header().Set("Location", "/v2/"+f.allowed+"/blobs/uploads/u1?state=x")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && strings.HasPrefix(rest, "/blobs/uploads/"):
		digest := r.URL.Query().Get("digest")
		if digest != digestOf(body) || r.URL.Query().Get("state") != "x" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.blobs[digest] = body
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && strings.HasPrefix(rest, "/manifests/"):
		if r.Header.Get("Content-Type") != "application/vnd.oci.image.manifest.v1+json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.manifests[strings.TrimPrefix(rest, "/manifests/")] = body
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "/manifests/"):
		manifest, ok := f.manifests[strings.TrimPrefix(rest, "/manifests/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		_, _ = w.Write(manifest)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newFakeRegistry(t *testing.T, allowed string) (*fakeRegistry, *httptest.Server) {
	t.Helper()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("AWS:password"))
	f := &fakeRegistry{authorization: auth, allowed: allowed, blobs: map[string][]byte{}, manifests: map[string][]byte{}}
	server := httptest.NewTLSServer(f)
	t.Cleanup(server.Close)
	return f, server
}

// A push uploads the layer and the config, each closed with its digest, then the manifest
// under the tag, and returns the manifest's digest.
func TestPushProbeImageUploadsTheBlobsThenTheManifest(t *testing.T) {
	f, server := newFakeRegistry(t, "prefix/tn-a/proj-0a1b2c3d/app")
	host := strings.TrimPrefix(server.URL, "https://")

	digest, err := PushProbeImage(context.Background(), server.Client(), host, "prefix/tn-a/proj-0a1b2c3d/app", f.authorization, "v1")

	if err != nil {
		t.Fatal(err)
	}
	manifest, ok := f.manifests["v1"]
	if !ok || digest != digestOf(manifest) {
		t.Fatalf("manifest under v1: %v, digest %s", ok, digest)
	}
	if len(f.blobs) != 2 {
		t.Errorf("blobs uploaded: %d, want the layer and the config", len(f.blobs))
	}
	for blob := range f.blobs {
		if !strings.Contains(string(manifest), blob) {
			t.Errorf("the manifest does not reference the uploaded blob %s", blob)
		}
	}
}

// A push to a repository the credential does not cover is the registry's DENIED, at the first
// request, and nothing lands.
func TestPushProbeImageReportsTheRegistrysDenial(t *testing.T) {
	f, server := newFakeRegistry(t, "prefix/tn-a/proj-0a1b2c3d/app")
	host := strings.TrimPrefix(server.URL, "https://")

	_, err := PushProbeImage(context.Background(), server.Client(), host, "prefix/tn-b/proj-0a1b2c3d/app", f.authorization, "v1")

	if !IsRegistryDenied(err) {
		t.Fatalf("err = %v, want the registry's DENIED", err)
	}
	if len(f.blobs) != 0 || len(f.manifests) != 0 {
		t.Errorf("a denied push left %d blobs and %d manifests", len(f.blobs), len(f.manifests))
	}
}

// A refusal for any other reason (no credential, a server error) is not a denial: the
// journey would otherwise pass on a registry that is down.
func TestOnlyA403DeniedIsADenial(t *testing.T) {
	for _, err := range []error{
		&RegistryRefusal{Status: http.StatusUnauthorized},
		&RegistryRefusal{Status: http.StatusForbidden, Code: "UNAUTHORIZED"},
		&RegistryRefusal{Status: http.StatusInternalServerError, Code: "DENIED"},
		errors.New("connection refused"),
	} {
		if IsRegistryDenied(err) {
			t.Errorf("%v was taken for a denial", err)
		}
	}
	if !IsRegistryDenied(&RegistryRefusal{Status: http.StatusForbidden, Code: "DENIED"}) {
		t.Error("403 DENIED was not taken for a denial")
	}
}

// Only AccessDeniedException is an IAM refusal; a missing repository or a throttle is not.
func TestIsAccessDeniedTakesOnlyAccessDeniedException(t *testing.T) {
	if !IsAccessDenied(&smithy.GenericAPIError{Code: "AccessDeniedException"}) {
		t.Error("AccessDeniedException was not taken for a refusal")
	}
	for _, code := range []string{"RepositoryNotFoundException", "ThrottlingException", "InvalidParameterException"} {
		if IsAccessDenied(&smithy.GenericAPIError{Code: code}) {
			t.Errorf("%s was taken for an IAM refusal", code)
		}
	}
	if IsAccessDenied(errors.New("AccessDeniedException")) {
		t.Error("a plain error naming AccessDeniedException was taken for an API refusal")
	}
}

// The access is read from the API as deployed; a missing piece is an error, never a default.
func TestParseTenantRegistryAccess(t *testing.T) {
	config := map[string]string{
		"LOOP_RUNTIME_TENANT_REGISTRY_ECR":             "true",
		"REGISTRY_URL":                                 "172.29.0.1:9597/loop-runtime-tenants",
		"LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN":        "arn:aws:iam::000000000000:role/loop-runtime-staging-tenant-registry",
		"LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS": "3600",
	}
	const apiRole = "arn:aws:iam::000000000000:role/loop-runtime-staging-core-loop-runtime-api"
	got, err := ParseTenantRegistryAccess(config, apiRole)
	if err != nil {
		t.Fatal(err)
	}
	if got.RegistryHost != "172.29.0.1:9597" || got.Prefix != "loop-runtime-tenants" || got.APIRoleARN != apiRole ||
		got.TenantRegistryRoleARN != config["LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN"] || got.KMSKeyARN != "" || got.SessionSeconds != 3600 {
		t.Errorf("access = %+v", got)
	}
	for name, mutate := range map[string]func(map[string]string){
		"not ECR":        func(c map[string]string) { c["LOOP_RUNTIME_TENANT_REGISTRY_ECR"] = "false" },
		"no prefix":      func(c map[string]string) { c["REGISTRY_URL"] = "172.29.0.1:9597" },
		"two levels":     func(c map[string]string) { c["REGISTRY_URL"] = "172.29.0.1:9597/a/b" },
		"no tenant role": func(c map[string]string) { delete(c, "LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN") },
		"no session":     func(c map[string]string) { delete(c, "LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS") },
		"bad session":    func(c map[string]string) { c["LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS"] = "1h" },
	} {
		bad := map[string]string{}
		for k, v := range config {
			bad[k] = v
		}
		mutate(bad)
		if _, err := ParseTenantRegistryAccess(bad, apiRole); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseTenantRegistryAccess(config, ""); err == nil {
		t.Error("a service account without a role was accepted")
	}
}

type recordingAssumeRole struct{ input *sts.AssumeRoleInput }

func (r *recordingAssumeRole) AssumeRoleWithWebIdentity(context.Context, *sts.AssumeRoleWithWebIdentityInput, ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	return nil, errors.New("not used by a tenant session")
}

func (r *recordingAssumeRole) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	r.input = in
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId: aws.String("AKIDEXAMPLE"), SecretAccessKey: aws.String("example"), SessionToken: aws.String("example"),
	}}, nil
}

// The journey's tenant session asks STS for what the API asks: the session duration the API
// is configured with, the tenant as the session name and the tenant tag.
func TestTenantSessionAsksForTheAPIsDuration(t *testing.T) {
	api := &recordingAssumeRole{}
	access := TenantRegistryAccess{TenantRegistryRoleARN: "arn:aws:iam::000000000000:role/tenant-registry", SessionSeconds: 3600}

	if _, err := TenantSession(context.Background(), api, access, "tn-a"); err != nil {
		t.Fatal(err)
	}

	in := api.input
	if aws.ToInt32(in.DurationSeconds) != 3600 || aws.ToString(in.RoleSessionName) != "tn-a" ||
		len(in.Tags) != 1 || aws.ToString(in.Tags[0].Key) != TenantTagKey || aws.ToString(in.Tags[0].Value) != "tn-a" {
		t.Errorf("AssumeRole input = %+v", in)
	}
}

// A pull reads the manifest a push wrote; the registry's refusal is a denial.
func TestPullManifestReadsWhatThePushWrote(t *testing.T) {
	f, server := newFakeRegistry(t, "p/tn-a/proj-0a1b2c3d/app")
	host := strings.TrimPrefix(server.URL, "https://")
	digest, err := PushProbeImage(context.Background(), server.Client(), host, "p/tn-a/proj-0a1b2c3d/app", f.authorization, "v1")
	if err != nil {
		t.Fatal(err)
	}

	got, err := PullManifest(context.Background(), server.Client(), host, "p/tn-a/proj-0a1b2c3d/app", f.authorization, "v1")
	if err != nil || got != digest {
		t.Errorf("PullManifest = %q, %v; want %q", got, err, digest)
	}
	_, err = PullManifest(context.Background(), server.Client(), host, "p/tn-b/proj-0e1f2a3b/app", f.authorization, "v1")
	if !IsRegistryDenied(err) {
		t.Errorf("a pull from another repository: err = %v, want 403 DENIED", err)
	}
}
