// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"
)

// PlatformBuckets are the buckets the platform writes to on an external
// S3-compatible store: sources and the dependency cache of builds, artifacts,
// logs, static assets and Velero backups. The platform runs no store of its own,
// so the store the environment names must hold them.
var PlatformBuckets = []string{
	"loop-runtime-builds",
	"loop-runtime-build-cache",
	"loop-runtime-artifacts",
	"loop-runtime-logs",
	"loop-runtime-static-assets",
	"velero-backups",
}

const (
	s3EndpointEnv   = "LOOP_RUNTIME_S3_ENDPOINT"
	s3RegionEnv     = "LOOP_RUNTIME_S3_REGION"
	s3AccessKeyEnv  = "LOOP_RUNTIME_S3_ACCESS_KEY"
	s3SecretKeyEnv  = "LOOP_RUNTIME_S3_SECRET_KEY"
	s3RegionDefault = "us-east-1"
)

// ObjectStoreBucketsSeed creates the platform buckets on the external object
// store of a local environment (the S3 of the AWS emulator). It reads the same
// LOOP_RUNTIME_S3_* variables the helmfiles and generate-secrets.sh read.
type ObjectStoreBucketsSeed struct{}

// NewObjectStoreBucketsSeed returns the seed instance for the registry.
func NewObjectStoreBucketsSeed() *ObjectStoreBucketsSeed { return &ObjectStoreBucketsSeed{} }

// Name is the CLI token: `loop-runtime-ops seed object-store-buckets`.
func (s *ObjectStoreBucketsSeed) Name() string { return "object-store-buckets" }

// Run creates every platform bucket the store does not hold yet.
func (s *ObjectStoreBucketsSeed) Run(d Deps) Result {
	if d.DryRun {
		return Result{Verdict: PASS, Reason: fmt.Sprintf("dry-run: would create the buckets %s", strings.Join(PlatformBuckets, ", "))}
	}
	client, region, err := objectStoreClient(d.Host)
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	var created []string
	for _, bucket := range PlatformBuckets {
		exists, err := client.BucketExists(d.Ctx, bucket)
		if err != nil {
			return Result{Verdict: FAIL, Reason: fmt.Sprintf("probe bucket %s: %v", bucket, err)}
		}
		if exists {
			continue
		}
		if err := client.MakeBucket(d.Ctx, bucket, minio.MakeBucketOptions{Region: region}); err != nil {
			return Result{Verdict: FAIL, Reason: fmt.Sprintf("create bucket %s: %v", bucket, err)}
		}
		created = append(created, bucket)
	}
	if len(created) == 0 {
		return Result{Verdict: PASS, Reason: "every platform bucket already exists"}
	}
	return Result{Verdict: PASS, Reason: fmt.Sprintf("created the buckets %s", strings.Join(created, ", "))}
}

// Verify fails naming the first platform bucket the store does not hold.
func (s *ObjectStoreBucketsSeed) Verify(d Deps) Result {
	client, _, err := objectStoreClient(d.Host)
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	for _, bucket := range PlatformBuckets {
		exists, err := client.BucketExists(d.Ctx, bucket)
		if err != nil {
			return Result{Verdict: FAIL, Reason: fmt.Sprintf("probe bucket %s: %v", bucket, err)}
		}
		if !exists {
			return Result{Verdict: FAIL, Reason: fmt.Sprintf("bucket %s does not exist", bucket)}
		}
	}
	return Result{Verdict: PASS, Reason: fmt.Sprintf("the %d platform buckets exist", len(PlatformBuckets))}
}

func objectStoreClient(h Host) (*minio.Client, string, error) {
	endpoint, accessKey, secretKey := h.getenv(s3EndpointEnv), h.getenv(s3AccessKeyEnv), h.getenv(s3SecretKeyEnv)
	for name, v := range map[string]string{s3EndpointEnv: endpoint, s3AccessKeyEnv: accessKey, s3SecretKeyEnv: secretKey} {
		if v == "" {
			return nil, "", fmt.Errorf("%s is not set: the platform runs no object store of its own, name the external one", name)
		}
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, "", fmt.Errorf("%s=%q must be http(s)://host[:port]", s3EndpointEnv, endpoint)
	}
	region := h.envOr(s3RegionEnv, s3RegionDefault)
	client, err := minio.New(u.Host, &minio.Options{
		Creds:        miniocreds.NewStaticV4(accessKey, secretKey, ""),
		Secure:       u.Scheme == "https",
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, "", fmt.Errorf("client for %s: %w", endpoint, err)
	}
	return client, region, nil
}

const (
	// platformNamespace is where the platform's own workloads and Secrets live.
	platformNamespace = "loop-runtime-system"
	// loopRuntimeAPIDeployment is the API Deployment seeds restart after a Secret changes.
	loopRuntimeAPIDeployment = "loop-runtime-api"
)
