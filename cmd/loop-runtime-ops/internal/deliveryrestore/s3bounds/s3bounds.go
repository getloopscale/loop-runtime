// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package s3bounds is the restore's side of the bound object of #1309: it puts the fence and
// lists every version, for deliveryrestore.Begin.
//
// The bucket has versioning, Object Lock with a default retention in compliance mode and no
// per-version retention, and lifecycle expires noncurrent versions only, so no delete marker
// is ever expected. Store is the object store; the S3 one is in s3.go.
package s3bounds

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore/boundobject"
)

// ErrPrecondition is a conditional PUT that found another version than it was conditioned on.
var ErrPrecondition = errors.New("the object changed since it was read")

// ErrNoObject is a GET of an object that has no current version.
var ErrNoObject = errors.New("the object has no current version")

// ErrNewerRestore is a fence of a newer generation than this restore's: another restore runs.
var ErrNewerRestore = errors.New("a newer restore already fenced the bound object")

// Listed is one version in a listing.
type Listed struct {
	VersionID string
	// DeleteMarker is a delete marker, which the bucket's rules never make.
	DeleteMarker bool
}

// Store is the bound object's key in its bucket.
type Store interface {
	// Current returns the current version's body and ETag, or ErrNoObject.
	Current(ctx context.Context) (body []byte, etag string, err error)
	// Put writes a version only when the current one has the ETag etag, or, with etag "",
	// only when there is none. Otherwise it returns ErrPrecondition.
	Put(ctx context.Context, body []byte, etag string) error
	// Versions lists every version of the key, delete markers included, oldest first,
	// through every page, and the store's time when it answered.
	Versions(ctx context.Context) (versions []Listed, storeTime time.Time, err error)
	// Version returns one version's body.
	Version(ctx context.Context, versionID string) ([]byte, error)
	// RetainUntil returns the end of a version's retention.
	RetainUntil(ctx context.Context, versionID string) (time.Time, error)
}

// Bounds implements deliveryrestore.Bounds over a Store.
type Bounds struct {
	Store        Store
	Installation string
	// Key verifies every version; Signer signs the fence. Both are the installation's.
	Key    ed25519.PublicKey
	Signer ed25519.PrivateKey
	Now    func() time.Time
}

var _ deliveryrestore.Bounds = Bounds{}

// maxFenceTries bounds the GET and conditional PUT loop. Each 412 means a writer put a
// bound in between; a writer stops once the fence is in, so a few tries are enough, and past
// them the restore fails loudly instead of spinning.
const maxFenceTries = 8

// Fence puts a fence of generation over the current version, conditional on its ETag. A fence
// of the same generation already there is an earlier try of this restore, and is kept.
func (b Bounds) Fence(ctx context.Context, generation int64) error {
	for range maxFenceTries {
		body, etag, err := b.Store.Current(ctx)
		fence := boundobject.Content{
			Schema: boundobject.Schema, Installation: b.Installation, Kind: boundobject.KindFence,
			Generation: generation, Sequence: 1, IssuedAt: b.Now(), LSN: "0/0",
		}
		switch {
		case errors.Is(err, ErrNoObject):
			etag = ""
		case err != nil:
			return fmt.Errorf("read the bound object before the fence: %w", err)
		default:
			cur, err := boundobject.Verify(body, b.Installation, b.Key)
			if err != nil {
				// The fence still goes over it: it stops the writers, and Versions returns
				// the bad version with no position, so the restore ends incomplete.
				break
			}
			if cur.Kind == boundobject.KindFence && cur.Generation == generation {
				return nil
			}
			if cur.Kind == boundobject.KindFence && cur.Generation > generation {
				return fmt.Errorf("%w: generation %d, this restore's is %d", ErrNewerRestore, cur.Generation, generation)
			}
			fence.Sequence = cur.Sequence + 1
			fence.Timeline, fence.LSN, fence.Timelines = cur.Timeline, cur.LSN, cur.Timelines
		}
		signed, err := boundobject.Sign(fence, b.Signer)
		if err != nil {
			return err
		}
		err = b.Store.Put(ctx, signed, etag)
		if errors.Is(err, ErrPrecondition) {
			continue
		}
		if err != nil {
			return fmt.Errorf("put the fence: %w", err)
		}
		return nil
	}
	return fmt.Errorf("put the fence: the bound object changed %d times in a row", maxFenceTries)
}

// Versions lists every version left, oldest first. A version that does not verify, or whose
// sequence does not grow in list order, is returned with no position, which Begin judges
// incomplete. A delete marker is an error: the bucket's rules never make one.
func (b Bounds) Versions(ctx context.Context) ([]deliveryrestore.Version, error) {
	listed, storeTime, err := b.Store.Versions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the bound object's versions: %w", err)
	}
	out := make([]deliveryrestore.Version, 0, len(listed))
	var last int64
	for _, l := range listed {
		if l.DeleteMarker {
			return nil, fmt.Errorf("the bound object has a delete marker, %s, which its bucket's rules never make", l.VersionID)
		}
		body, err := b.Store.Version(ctx, l.VersionID)
		if err != nil {
			return nil, fmt.Errorf("read version %s: %w", l.VersionID, err)
		}
		until, err := b.Store.RetainUntil(ctx, l.VersionID)
		if err != nil {
			return nil, fmt.Errorf("read the retention of version %s: %w", l.VersionID, err)
		}
		c, err := boundobject.Verify(body, b.Installation, b.Key)
		if err != nil || c.Sequence <= last {
			out = append(out, deliveryrestore.Version{})
			continue
		}
		last = c.Sequence
		lsn, err := boundobject.ParseLSN(c.LSN)
		if err != nil {
			return nil, err
		}
		out = append(out, deliveryrestore.Version{
			Position:  deliveryrestore.Position{Timeline: c.Timeline, LSN: lsn},
			Fence:     c.Kind == boundobject.KindFence,
			Locked:    until.After(storeTime),
			Timelines: c.Timelines,
		})
	}
	return out, nil
}
