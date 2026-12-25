// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package s3bounds

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// S3API is what S3Store calls on an S3 client.
type S3API interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	ListObjectVersions(context.Context, *s3.ListObjectVersionsInput, ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error)
	GetObjectRetention(context.Context, *s3.GetObjectRetentionInput, ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error)
}

// S3Store is the bound object's key in an S3 bucket.
type S3Store struct {
	Client S3API
	Bucket string
	Key    string
}

var _ Store = S3Store{}

// maxBody bounds what a GET reads: a version is a few hundred bytes.
const maxBody = 64 << 10

func code(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func status(err error) int {
	var resp *smithyhttp.ResponseError
	if errors.As(err, &resp) {
		return resp.HTTPStatusCode()
	}
	return 0
}

func readBody(r io.ReadCloser) ([]byte, error) {
	defer r.Close()
	body, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("the version is larger than %d bytes", maxBody)
	}
	return body, nil
}

func (s S3Store) Current(ctx context.Context) ([]byte, string, error) {
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.Bucket, Key: &s.Key})
	if err != nil {
		// A current delete marker answers 404 NoSuchKey too; Versions reports it.
		if code(err) == "NoSuchKey" || status(err) == http.StatusNotFound {
			return nil, "", ErrNoObject
		}
		return nil, "", err
	}
	body, err := readBody(out.Body)
	if err != nil {
		return nil, "", err
	}
	if out.ETag == nil || *out.ETag == "" {
		return nil, "", errors.New("the GET returned no ETag")
	}
	return body, *out.ETag, nil
}

func (s S3Store) Put(ctx context.Context, body []byte, etag string) error {
	in := &s3.PutObjectInput{
		Bucket: &s.Bucket, Key: &s.Key, Body: bytes.NewReader(body),
		ContentType: aws.String("application/json"),
	}
	if etag == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(etag)
	}
	_, err := s.Client.PutObject(ctx, in)
	// 409 ConditionalRequestConflict is a concurrent conditional write to the same key: the
	// other one may have landed, so it is the same answer as a failed condition.
	if code(err) == "PreconditionFailed" || code(err) == "ConditionalRequestConflict" ||
		status(err) == http.StatusPreconditionFailed {
		return fmt.Errorf("%w: %w", ErrPrecondition, err)
	}
	return err
}

// Versions pages through ListObjectVersions with the key as prefix, keeps the key's own
// entries, and reverses S3's newest-first order. A listing that says it is truncated but gives
// no marker to go on is an error, not an end.
func (s S3Store) Versions(ctx context.Context) ([]Listed, time.Time, error) {
	var newestFirst []Listed
	var storeTime time.Time
	var keyMarker, versionMarker *string
	for {
		out, err := s.Client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
			Bucket: &s.Bucket, Prefix: &s.Key, KeyMarker: keyMarker, VersionIdMarker: versionMarker,
		})
		if err != nil {
			return nil, time.Time{}, err
		}
		if storeTime.IsZero() {
			if storeTime, err = responseDate(out.ResultMetadata); err != nil {
				return nil, time.Time{}, err
			}
		}
		page, err := pageEntries(out, s.Key)
		if err != nil {
			return nil, time.Time{}, err
		}
		newestFirst = append(newestFirst, page...)
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		if out.NextKeyMarker == nil || out.NextVersionIdMarker == nil {
			return nil, time.Time{}, errors.New("the listing is truncated and gives no marker to continue from")
		}
		keyMarker, versionMarker = out.NextKeyMarker, out.NextVersionIdMarker
	}
	slices.Reverse(newestFirst)
	return newestFirst, storeTime, nil
}

// pageEntries keeps the key's own versions of a page, in S3's newest-first order. S3 lists
// delete markers apart; the bucket's rules never make one, so any is returned for Versions
// to refuse, and their place in the order does not matter.
func pageEntries(out *s3.ListObjectVersionsOutput, key string) ([]Listed, error) {
	var page []Listed
	for _, v := range out.Versions {
		if aws.ToString(v.Key) != key {
			continue
		}
		if v.VersionId == nil || *v.VersionId == "" || *v.VersionId == "null" {
			return nil, errors.New("a version has no version id: the bucket is not versioned")
		}
		page = append(page, Listed{VersionID: *v.VersionId})
	}
	for _, m := range out.DeleteMarkers {
		if aws.ToString(m.Key) == key {
			page = append(page, Listed{VersionID: aws.ToString(m.VersionId), DeleteMarker: true})
		}
	}
	return page, nil
}

func responseDate(meta middleware.Metadata) (time.Time, error) {
	raw, ok := awsmiddleware.GetRawResponse(meta).(*smithyhttp.Response)
	if !ok || raw == nil {
		return time.Time{}, errors.New("the listing's response has no Date to judge retention by")
	}
	d, err := http.ParseTime(raw.Header.Get("Date"))
	if err != nil {
		return time.Time{}, fmt.Errorf("the listing's Date header %q: %w", raw.Header.Get("Date"), err)
	}
	return d, nil
}

func (s S3Store) Version(ctx context.Context, versionID string) ([]byte, error) {
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.Bucket, Key: &s.Key, VersionId: &versionID})
	if err != nil {
		return nil, err
	}
	return readBody(out.Body)
}

func (s S3Store) RetainUntil(ctx context.Context, versionID string) (time.Time, error) {
	out, err := s.Client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: &s.Bucket, Key: &s.Key, VersionId: &versionID})
	if err != nil {
		return time.Time{}, err
	}
	if out.Retention == nil || out.Retention.RetainUntilDate == nil {
		return time.Time{}, fmt.Errorf("version %s has no retention", versionID)
	}
	if !strings.EqualFold(string(out.Retention.Mode), "COMPLIANCE") {
		return time.Time{}, fmt.Errorf("version %s is retained in mode %q, not COMPLIANCE", versionID, out.Retention.Mode)
	}
	return *out.Retention.RetainUntilDate, nil
}
