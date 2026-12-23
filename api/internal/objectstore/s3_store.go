// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package objectstore is the platform's one entry point to S3-compatible
// object storage (MinIO in-cluster, DigitalOcean Spaces, Amazon S3).
//
// Request signing is delegated to minio-go, the maintained client the
// operators module already uses against the same stores: AWS Signature V4 is an
// authentication protocol, and the hand-rolled version this package replaced
// mis-signed any key needing URI encoding. Consumers depend on their own
// narrow interfaces (an uploader, a URL signer); S3Store satisfies them.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// signingRegion is the SigV4 region both MinIO and DigitalOcean Spaces
	// accept for path-style requests, and the AWS region when none is set.
	signingRegion = "us-east-1"
	// uploadTimeout bounds one upload end to end.
	uploadTimeout = 60 * time.Second
	// uploadPartSize bounds the memory an upload of unknown length buffers per
	// part; without it the client sizes parts for a 5 TiB object.
	uploadPartSize = 16 << 20
	maxPresignTTL  = 7 * 24 * time.Hour
)

// S3Store uploads objects and signs download URLs against one S3-compatible
// endpoint. A static-key store addresses objects path-style,
// {endpoint}/{bucket}/{key}; an AWS store does so on any host but amazonaws.com.
//
// What the platform needs of the backend, and so of any store it runs against:
//   - strong read-after-write: an object stored, listed or deleted is seen so by
//     the next request (Amazon S3 since December 2020, MinIO);
//   - ListObjectsV2 in ascending UTF-8 key order with StartAfter, which the
//     source reconciler pages by (a general purpose S3 bucket; not an S3
//     directory bucket, which lists in no order);
//   - unversioned buckets for sources: Remove sends a DELETE without a version
//     id, which on a versioned bucket only adds a delete marker and keeps the
//     data;
//   - incomplete multipart uploads aborted after they are abandoned: on Amazon
//     S3 by the bucket's lifecycle rule (infra-modules storage/s3-bucket,
//     abort-incomplete-multipart-uploads), elsewhere by AbortUploads, which the
//     source reconciler calls.
type S3Store struct {
	client *minio.Client
	// lifecycleAbortsUploads is set for Amazon S3, whose buckets abort
	// incomplete uploads by lifecycle and whose role is granted no
	// ListBucketMultipartUploads: AbortUploads then lists nothing.
	lifecycleAbortsUploads bool
}

// NewS3Store builds a store for endpoint, which may be a full URL
// ("https://nyc3.digitaloceanspaces.com") or a bare host[:port]; a bare host
// is treated as plain HTTP, as in-cluster MinIO is. It signs with the static
// key pair; NewAWSS3Store signs with the AWS credential chain instead.
func NewS3Store(endpoint, accessKey, secretKey string) (*S3Store, error) {
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("objectstore: a static key needs both an access key and a secret key")
	}
	return newS3Store(endpoint, signingRegion, minio.BucketLookupPath, miniocreds.NewStaticV4(accessKey, secretKey, ""))
}

func newS3Store(endpoint, region string, lookup minio.BucketLookupType, creds *miniocreds.Credentials) (*S3Store, error) {
	host, secure, err := parseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(host, &minio.Options{
		Creds:        creds,
		Secure:       secure,
		Region:       region,
		BucketLookup: lookup,
		Transport:    otelhttp.NewTransport(http.DefaultTransport),
	})
	if err != nil {
		return nil, fmt.Errorf("objectstore: client for %s: %w", host, err)
	}
	return &S3Store{client: client}, nil
}

func parseEndpoint(endpoint string) (host string, secure bool, err error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return "", false, fmt.Errorf("objectstore: endpoint is empty")
	}
	if !strings.Contains(endpoint, "://") {
		return endpoint, false, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", false, fmt.Errorf("objectstore: invalid endpoint %q: %w", endpoint, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false, fmt.Errorf("objectstore: endpoint %q: scheme must be http or https", endpoint)
	}
	if u.Host == "" || u.Path != "" {
		return "", false, fmt.Errorf("objectstore: endpoint %q must be scheme://host[:port]", endpoint)
	}
	return u.Host, u.Scheme == "https", nil
}

// Upload writes data to bucket/key: one signed PUT when the length is known,
// otherwise a multipart upload in bounded parts.
func (s *S3Store) Upload(ctx context.Context, bucket, key string, data io.Reader) error {
	ctx, span := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.source.upload",
		trace.WithAttributes(
			attribute.String("loop-runtime.s3.bucket", bucket),
			attribute.String("loop-runtime.s3.key", key),
		))
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	info, err := s.client.PutObject(ctx, bucket, key, data, knownLength(data), minio.PutObjectOptions{
		ContentType: "application/octet-stream",
		PartSize:    uploadPartSize,
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "upload failed")
		return fmt.Errorf("objectstore: upload %s/%s: %w", bucket, key, err)
	}
	span.SetAttributes(attribute.Int64("loop-runtime.s3.size_bytes", info.Size))
	return nil
}

// knownLength returns the byte count still to be read from data when the
// reader can tell (in-memory readers, regular files), so the upload is a
// single signed PUT; otherwise -1, and the client streams it in parts.
func knownLength(data io.Reader) int64 {
	switch r := data.(type) {
	case interface{ Len() int }:
		return int64(r.Len())
	case *os.File:
		fi, err := r.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			return -1
		}
		pos, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return -1
		}
		return fi.Size() - pos
	}
	return -1
}

// Presign returns a presigned GET URL for bucket/key, computed locally with no
// round trip, so a client can download without holding the store's keys. A
// TTL below one second defaults to one hour; above seven days (the SigV4
// maximum) it is clamped.
func (s *S3Store) Presign(ctx context.Context, bucket, key string, ttl time.Duration) (string, error) {
	if bucket == "" || key == "" {
		return "", fmt.Errorf("objectstore: bucket and key are required")
	}
	if ttl < time.Second {
		ttl = time.Hour
	}
	if ttl > maxPresignTTL {
		ttl = maxPresignTTL
	}
	u, err := s.client.PresignedGetObject(ctx, bucket, key, ttl, url.Values{})
	if err != nil {
		return "", fmt.Errorf("objectstore: presign %s/%s: %w", bucket, key, err)
	}
	return u.String(), nil
}

// Open returns the content of an object. The caller closes it.
//
// GetObject is lazy: it answers before any request is sent. The Stat makes a
// missing object, or a store that cannot be reached, an error here, before the
// caller has started writing a response.
func (s *S3Store) Open(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	if bucket == "" || key == "" {
		return nil, fmt.Errorf("objectstore: bucket and key are required")
	}
	object, err := s.client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("objectstore: open %s/%s: %w", bucket, key, err)
	}
	if _, err := object.Stat(); err != nil {
		_ = object.Close()
		// The stat is a HEAD: a 404 has no body, so the client reports NoSuchKey for a
		// missing bucket too. Ask once, on a miss only, so a store that is not set up
		// is not taken for an absent object.
		if IsNotFound(err) {
			exists, bucketErr := s.client.BucketExists(ctx, bucket)
			switch {
			case bucketErr != nil:
				// The miss is not confirmed: report the failed probe, never a miss.
				err = fmt.Errorf("object not found and the bucket check failed: %w", bucketErr)
			case !exists:
				err = minio.ErrorResponse{Code: "NoSuchBucket", BucketName: bucket, StatusCode: http.StatusNotFound,
					Message: "The specified bucket does not exist"}
			}
		}
		return nil, fmt.Errorf("objectstore: open %s/%s: %w", bucket, key, err)
	}
	return object, nil
}

// Remove deletes the one object at key. A key that does not exist is not an
// error: S3 answers a delete of it the same way.
func (s *S3Store) Remove(ctx context.Context, bucket, key string) error {
	if bucket == "" || key == "" {
		return fmt.Errorf("objectstore: bucket and key are required")
	}
	if err := s.client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("objectstore: remove %s/%s: %w", bucket, key, err)
	}
	return nil
}

// ListPage returns, in key order, at most max keys of bucket under prefix that
// sort after startAfter; fewer than max means there are no more. One page is
// held in memory, never the whole bucket.
func (s *S3Store) ListPage(ctx context.Context, bucket, prefix, startAfter string, max int) ([]string, error) {
	if bucket == "" || max <= 0 {
		return nil, fmt.Errorf("objectstore: list needs a bucket and a page size, got %q and %d", bucket, max)
	}
	// Cancelling the context ends the listing once the page is full.
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	keys := make([]string, 0, max)
	for object := range s.client.ListObjects(listCtx, bucket, minio.ListObjectsOptions{
		Prefix: prefix, Recursive: true, StartAfter: startAfter, MaxKeys: max,
	}) {
		if object.Err != nil {
			return nil, fmt.Errorf("objectstore: list %s/%s after %q: %w", bucket, prefix, startAfter, object.Err)
		}
		keys = append(keys, object.Key)
		if len(keys) == max {
			break
		}
	}
	return keys, nil
}

// AbortUploads aborts each incomplete multipart upload of bucket that started
// before startedBefore and whose key match accepts, and returns how many it
// aborted. Every other upload is left alone; an abort that fails does not stop
// the others, and the failures are returned together. On Amazon S3 the
// bucket's lifecycle rule aborts them, and nothing is listed.
func (s *S3Store) AbortUploads(ctx context.Context, bucket string, startedBefore time.Time, match func(key string) bool) (int, error) {
	if bucket == "" || match == nil {
		return 0, fmt.Errorf("objectstore: aborting uploads needs a bucket and a key filter")
	}
	if s.lifecycleAbortsUploads {
		return 0, nil
	}
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	core := minio.Core{Client: s.client}
	aborted := 0
	var failed []error
	for upload := range s.client.ListIncompleteUploads(listCtx, bucket, "", true) {
		if upload.Err != nil {
			return aborted, errors.Join(append(failed, fmt.Errorf("objectstore: list the incomplete uploads of %s: %w", bucket, upload.Err))...)
		}
		if !upload.Initiated.Before(startedBefore) || !match(upload.Key) {
			continue
		}
		if err := core.AbortMultipartUpload(ctx, bucket, upload.Key, upload.UploadID); err != nil {
			failed = append(failed, fmt.Errorf("objectstore: abort the upload %s of %s/%s: %w", upload.UploadID, bucket, upload.Key, err))
			continue
		}
		aborted++
	}
	return aborted, errors.Join(failed...)
}

// DeletePrefix removes every object whose key starts with prefix. The prefix
// must end in "/" so it names a directory: "artifacts/acme/art-1" would also
// match the objects of "artifacts/acme/art-10".
func (s *S3Store) DeletePrefix(ctx context.Context, bucket, prefix string) error {
	if bucket == "" || prefix == "" || prefix == "/" || !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("objectstore: delete needs a bucket and a prefix ending in \"/\", got %q", prefix)
	}
	listed := s.client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true})
	toDelete := make(chan minio.ObjectInfo)
	var listErr error
	go func() {
		defer close(toDelete)
		for object := range listed {
			if object.Err != nil {
				listErr = object.Err
				return
			}
			select {
			case toDelete <- object:
			case <-ctx.Done():
				return
			}
		}
	}()
	var removeErr error
	for result := range s.client.RemoveObjects(ctx, bucket, toDelete, minio.RemoveObjectsOptions{}) {
		if removeErr == nil {
			removeErr = fmt.Errorf("objectstore: delete %s/%s: %w", bucket, result.ObjectName, result.Err)
		}
	}
	if listErr != nil {
		return fmt.Errorf("objectstore: list %s/%s: %w", bucket, prefix, listErr)
	}
	return removeErr
}

// FromConfig is the object store the platform's source archives live in, built the
// one way every binary builds it: a static key when the endpoint, access key and secret
// key are all set, else the AWS credential chain when awsCredentials is set, else none
// (nil, nil).
func FromConfig(endpoint, accessKey, secretKey string, awsCredentials bool) (*S3Store, error) {
	switch {
	case endpoint != "" && accessKey != "" && secretKey != "":
		return NewS3Store(endpoint, accessKey, secretKey)
	case awsCredentials:
		return NewAWSS3Store(endpoint)
	}
	return nil, nil
}

// IsNotFound reports whether err says the object does not exist, as opposed to a
// missing bucket or a store that refused or could not be reached.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	var response minio.ErrorResponse
	if !errors.As(err, &response) {
		return false
	}
	switch response.Code {
	case "NoSuchKey", "NotFound":
		return true
	}
	return false
}
