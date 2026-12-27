// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/minio/minio-go/v7"
)

// The conditional writes of a versioned bucket, for the results service of workflow runs
// (formal/runs/WorkflowRun.tla): a key is taken once by a create that only succeeds while the
// key is empty, and is later only replaced with the precondition of the exact object it holds.
// No method here deletes a key; RemoveVersion deletes one version by its ID.

var (
	// ErrKeyTaken is a create refused because the key already holds an object, or a
	// replacement refused because the key no longer holds the object it named.
	ErrKeyTaken = errors.New("objectstore: the key does not hold what the write required")
	// ErrConditionalConflict is a conditional write that lost to a concurrent write of the
	// same key while it was in flight (Amazon S3 answers 409 ConditionalRequestConflict).
	// What the key holds is unknown: read it again.
	ErrConditionalConflict = errors.New("objectstore: a concurrent write of the key was in flight")
	// ErrNoObject is a key, or a version of it, that holds no object.
	ErrNoObject = errors.New("objectstore: no object at the key")
)

// ObjectHead is what a key holds, as a HEAD read it.
type ObjectHead struct {
	VersionID string
	ETag      string
	Size      int64
	// Metadata is the object's user metadata, with lower-case names and without the
	// x-amz-meta- prefix.
	Metadata map[string]string
}

// CreateIfAbsent stores body at bucket/key only if the key holds no object
// (If-None-Match: *), with the user metadata meta, and returns the version the bucket gave
// it. A key that holds an object is ErrKeyTaken; a concurrent conditional write in flight is
// ErrConditionalConflict. size is the exact length of body.
func (s *S3Store) CreateIfAbsent(ctx context.Context, bucket, key string, body io.Reader, size int64, meta map[string]string) (string, error) {
	opts := minio.PutObjectOptions{UserMetadata: meta, DisableMultipart: true}
	opts.SetMatchETagExcept("*")
	return s.conditionalPut(ctx, "create", bucket, key, body, size, opts)
}

// ReplaceIfMatch stores body at bucket/key only if the key still holds the object whose
// ETag is etag (If-Match), and returns the new version. Anything else at the key is
// ErrKeyTaken.
func (s *S3Store) ReplaceIfMatch(ctx context.Context, bucket, key, etag string, body io.Reader, size int64, meta map[string]string) (string, error) {
	if etag == "" {
		return "", fmt.Errorf("objectstore: replace %s/%s needs the ETag it replaces", bucket, key)
	}
	opts := minio.PutObjectOptions{UserMetadata: meta, DisableMultipart: true}
	opts.SetMatchETag(etag)
	return s.conditionalPut(ctx, "replace", bucket, key, body, size, opts)
}

func (s *S3Store) conditionalPut(ctx context.Context, what, bucket, key string, body io.Reader, size int64, opts minio.PutObjectOptions) (string, error) {
	if bucket == "" || key == "" || size < 0 {
		return "", fmt.Errorf("objectstore: %s needs a bucket, a key and a known size", what)
	}
	info, err := s.client.PutObject(ctx, bucket, key, body, size, opts)
	if err != nil {
		return "", fmt.Errorf("objectstore: %s %s/%s: %w", what, bucket, key, classify(err))
	}
	if info.VersionID == "" || info.VersionID == "null" {
		// An unversioned or suspended bucket: a later write could take the key's data
		// with no trace, which the results service must never allow.
		return "", fmt.Errorf("objectstore: %s %s/%s: the bucket gave no version: versioning is not enabled", what, bucket, key)
	}
	return info.VersionID, nil
}

// Head reads what bucket/key holds now. A key with no object is ErrNoObject.
func (s *S3Store) Head(ctx context.Context, bucket, key string) (ObjectHead, error) {
	return s.head(ctx, bucket, key, "")
}

// HeadVersion reads one version of bucket/key. A version that does not exist is ErrNoObject.
func (s *S3Store) HeadVersion(ctx context.Context, bucket, key, versionID string) (ObjectHead, error) {
	if versionID == "" {
		return ObjectHead{}, fmt.Errorf("objectstore: head %s/%s needs a version", bucket, key)
	}
	return s.head(ctx, bucket, key, versionID)
}

func (s *S3Store) head(ctx context.Context, bucket, key, versionID string) (ObjectHead, error) {
	if bucket == "" || key == "" {
		return ObjectHead{}, fmt.Errorf("objectstore: bucket and key are required")
	}
	info, err := s.client.StatObject(ctx, bucket, key, minio.StatObjectOptions{VersionID: versionID})
	if err != nil {
		return ObjectHead{}, fmt.Errorf("objectstore: head %s/%s: %w", bucket, key, classify(err))
	}
	if info.IsDeleteMarker {
		return ObjectHead{}, fmt.Errorf("objectstore: head %s/%s: %w", bucket, key, ErrNoObject)
	}
	meta := make(map[string]string, len(info.UserMetadata))
	for k, v := range info.UserMetadata {
		meta[strings.ToLower(strings.TrimPrefix(strings.ToLower(k), "x-amz-meta-"))] = v
	}
	return ObjectHead{VersionID: info.VersionID, ETag: info.ETag, Size: info.Size, Metadata: meta}, nil
}

// OpenVersion returns the content of one version of bucket/key. The caller closes it.
func (s *S3Store) OpenVersion(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, error) {
	if bucket == "" || key == "" || versionID == "" {
		return nil, fmt.Errorf("objectstore: open needs a bucket, a key and a version")
	}
	object, err := s.client.GetObject(ctx, bucket, key, minio.GetObjectOptions{VersionID: versionID})
	if err != nil {
		return nil, fmt.Errorf("objectstore: open %s/%s version %s: %w", bucket, key, versionID, classify(err))
	}
	if _, err := object.Stat(); err != nil {
		_ = object.Close()
		return nil, fmt.Errorf("objectstore: open %s/%s version %s: %w", bucket, key, versionID, classify(err))
	}
	return object, nil
}

// RemoveVersion deletes one version of bucket/key by its ID; the key keeps its other
// versions and what it holds now, unless that was the version removed. A version already
// gone is not an error.
func (s *S3Store) RemoveVersion(ctx context.Context, bucket, key, versionID string) error {
	if bucket == "" || key == "" || versionID == "" || versionID == "null" {
		return fmt.Errorf("objectstore: remove needs a bucket, a key and a version")
	}
	if err := s.client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{VersionID: versionID}); err != nil {
		return fmt.Errorf("objectstore: remove %s/%s version %s: %w", bucket, key, versionID, classify(err))
	}
	return nil
}

// VersioningEnabled reports whether bucket keeps every version of its objects.
func (s *S3Store) VersioningEnabled(ctx context.Context, bucket string) (bool, error) {
	cfg, err := s.client.GetBucketVersioning(ctx, bucket)
	if err != nil {
		return false, fmt.Errorf("objectstore: versioning of %s: %w", bucket, classify(err))
	}
	return cfg.Enabled(), nil
}

// classify maps the store's answers the results service decides on to this package's errors,
// keeping the store's own error underneath.
func classify(err error) error {
	resp := minio.ToErrorResponse(err)
	switch {
	case resp.StatusCode == http.StatusPreconditionFailed || resp.Code == "PreconditionFailed":
		return fmt.Errorf("%w: %w", ErrKeyTaken, err)
	case resp.Code == "ConditionalRequestConflict" || (resp.StatusCode == http.StatusConflict && resp.Code == "OperationAborted"):
		return fmt.Errorf("%w: %w", ErrConditionalConflict, err)
	case resp.Code == "NoSuchKey" || resp.Code == "NoSuchVersion" ||
		(resp.StatusCode == http.StatusNotFound && resp.Code != "NoSuchBucket"):
		return fmt.Errorf("%w: %w", ErrNoObject, err)
	}
	return err
}
