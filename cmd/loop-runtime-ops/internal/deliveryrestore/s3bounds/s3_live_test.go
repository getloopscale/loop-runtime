// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build s3live

// Runs against a real object store, with versioning, Object Lock and conditional writes:
//
//	LOOP_RUNTIME_BOUNDS_S3_ENDPOINT=https://... LOOP_RUNTIME_BOUNDS_S3_CA=ca.pem \
//	AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... go test -tags s3live ./internal/deliveryrestore/s3bounds/
//
// It creates a bucket of its own, locked for a day in compliance mode, which it cannot delete.

package s3bounds

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore"
)

func liveClient(t *testing.T) *s3.Client {
	t.Helper()
	endpoint := os.Getenv("LOOP_RUNTIME_BOUNDS_S3_ENDPOINT")
	id, secret := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
	if endpoint == "" || id == "" || secret == "" {
		t.Fatal("the s3live tag needs LOOP_RUNTIME_BOUNDS_S3_ENDPOINT, AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
	}
	httpClient := http.DefaultClient
	if ca := os.Getenv("LOOP_RUNTIME_BOUNDS_S3_CA"); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatalf("%s holds no certificate", ca)
		}
		httpClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	}
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, HTTPClient: httpClient,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
		}),
	})
}

func TestBoundObjectOnARealStore(t *testing.T) {
	ctx := context.Background()
	client := liveClient(t)
	bucket := fmt.Sprintf("restore-bounds-live-%d", time.Now().Unix())
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket, ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket: &bucket,
		ObjectLockConfiguration: &types.ObjectLockConfiguration{
			ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule:              &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{Mode: types.ObjectLockRetentionModeCompliance, Days: aws.Int32(1)}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	store := S3Store{Client: client, Bucket: bucket, Key: "installations/inst-1/restore/bound.json"}
	f.b.Store = store
	f.b.Now = time.Now
	// The writer's first bound, then a second over it.
	put := func(lsn uint64) {
		f.seq++
		f.writeBound(t, store, 1, lsn)
	}
	put(0x100)
	_, staleETag, err := store.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	put(0x200)
	if err := store.Put(ctx, []byte(`{"late":true}`), staleETag); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("a PUT on a stale ETag: err = %v, want ErrPrecondition", err)
	}
	if err := store.Put(ctx, []byte(`{"first":true}`), ""); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("a first PUT over a current version: err = %v, want ErrPrecondition", err)
	}
	if err := f.b.Fence(ctx, 7); err != nil {
		t.Fatal(err)
	}
	vs, err := f.b.Versions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := "[{1/0/100 false true [1]} {1/0/200 false true [1]} {1/0/200 true true [1]}]"
	if fmt.Sprint(vs) != want {
		t.Errorf("versions = %v, want %s", vs, want)
	}
	res, err := deliveryrestore.Begin(ctx, deliveryrestore.Procedure{
		Bounds: f.b, Database: endAt{deliveryrestore.Position{Timeline: 1, LSN: 0x300}}, Generation: 7,
	})
	if err != nil || !res.HistoryComplete {
		t.Errorf("Begin = %+v, %v: want a complete history", res, err)
	}
	// The fence's retry keeps it; the versions do not change.
	if err := f.b.Fence(ctx, 7); err != nil {
		t.Fatal(err)
	}
	again, err := f.b.Versions(ctx)
	if err != nil || len(again) != len(vs) {
		t.Errorf("after a second fence: %v, %v; want the same %d versions", again, err, len(vs))
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &store.Key, VersionId: aws.String(firstVersion(t, client, bucket, store.Key))}); err == nil {
		t.Error("a version in compliance retention was deleted")
	}
}

func firstVersion(t *testing.T, client *s3.Client, bucket, key string) string {
	t.Helper()
	out, err := client.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &key})
	if err != nil || len(out.Versions) == 0 {
		t.Fatalf("list: %v", err)
	}
	return aws.ToString(out.Versions[len(out.Versions)-1].VersionId)
}
