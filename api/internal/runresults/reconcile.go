// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package runresults

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Probe reads the bucket and records a completed probe, so the output deadline may count
// the slot it falls in. A bucket whose versioning is not enabled fails the probe: every
// guarantee of the keys rests on it, and the deadline must not count while it is broken.
func (s *Service) Probe(ctx context.Context) error {
	enabled, err := s.Objects.VersioningEnabled(ctx, s.Bucket)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	if !enabled {
		return fmt.Errorf("runresults: bucket %s does not have versioning enabled", s.Bucket)
	}
	return s.Runs.Probe(ctx)
}

// ResolveIntents takes at most batch open upload intents and resolves those it can: a key
// that holds the producer's output is recorded, a key that holds the service's seal is
// marked sealed, and an empty key the run allows sealing is sealed. It returns how many it
// resolved. One intent that fails does not stop the others; the failures come back
// together.
func (s *Service) ResolveIntents(ctx context.Context, batch int) (int, error) {
	intents, err := s.Runs.OpenIntents(ctx, batch)
	if err != nil {
		return 0, err
	}
	resolved := 0
	var failed []error
	for _, in := range intents {
		done, err := s.resolve(ctx, in)
		if err != nil {
			failed = append(failed, fmt.Errorf("intent of pod %s of run %s: %w", in.PodUID, in.RunID, err))
			continue
		}
		if done {
			resolved++
		}
	}
	return resolved, errors.Join(failed...)
}

func (s *Service) resolve(ctx context.Context, in ports.RunIntent) (bool, error) {
	_, err := s.readBack(ctx, in)
	switch {
	case err == nil, errors.Is(err, ErrKeySealed):
		return true, nil
	case !errors.Is(err, objectstore.ErrNoObject):
		return false, err
	}
	// The key is empty. SealSend: only once the pod's outcome is known and, for a producer
	// that succeeded, its run can no longer use the key.
	may, err := s.Runs.MaySeal(ctx, in.RunID, in.PodUID)
	if err != nil || !may {
		return false, err
	}
	key := OutputKey(in.TenantID, in.RunID, in.PodUID)
	_, err = s.Objects.CreateIfAbsent(ctx, s.Bucket, key, bytes.NewReader(nil), 0, map[string]string{metaKind: kindSeal})
	if err != nil && !errors.Is(err, objectstore.ErrKeyTaken) && !errors.Is(err, objectstore.ErrConditionalConflict) {
		return false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	// SealMark: whichever create took the key decides, the seal or a PUT that was in flight.
	_, err = s.readBack(ctx, in)
	switch {
	case err == nil, errors.Is(err, ErrKeySealed):
		return true, nil
	case errors.Is(err, objectstore.ErrNoObject):
		return false, fmt.Errorf("%w: the key of pod %s is empty after the seal", ErrStoreUnavailable, in.PodUID)
	}
	return false, err
}

// CollectOutputs takes at most batch losing outputs of ended runs and replaces each one
// with a tombstone: it marks the output collected, replaces the object at its key under
// If-Match of that exact object, removes the losing version by its ID, and records the
// tombstone. It returns how many it tombstoned.
func (s *Service) CollectOutputs(ctx context.Context, batch int) (int, error) {
	outputs, err := s.Runs.OutputsToCollect(ctx, batch)
	if err != nil {
		return 0, err
	}
	done := 0
	var failed []error
	for _, o := range outputs {
		ok, err := s.collect(ctx, o)
		if err != nil {
			failed = append(failed, fmt.Errorf("output %s of run %s: %w", o.OutputID, o.RunID, err))
			continue
		}
		if ok {
			done++
		}
	}
	return done, errors.Join(failed...)
}

func (s *Service) collect(ctx context.Context, o ports.RunOutputToCollect) (bool, error) {
	if !o.Collected {
		ok, err := s.Runs.CollectOutput(ctx, o.OutputID)
		if err != nil || !ok {
			return false, err
		}
	}
	head, err := s.Objects.Head(ctx, s.Bucket, o.ObjectKey)
	if err != nil {
		// A collected output's key is never empty: a tombstone or the output is there.
		return false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	switch {
	case head.Metadata[metaKind] == kindTombstone:
	case head.VersionID == o.ObjectVersion:
		_, err := s.Objects.ReplaceIfMatch(ctx, s.Bucket, o.ObjectKey, head.ETag, bytes.NewReader(nil), 0,
			map[string]string{metaKind: kindTombstone})
		if err != nil {
			// ErrKeyTaken: another pass replaced it first; the next pass reads it again.
			return false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
	default:
		return false, fmt.Errorf("the key %s holds version %s, neither output %s nor a tombstone: %w",
			o.ObjectKey, head.VersionID, o.ObjectVersion, ports.ErrRunIntegrity)
	}
	if err := s.Objects.RemoveVersion(ctx, s.Bucket, o.ObjectKey, o.ObjectVersion); err != nil {
		return false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	if err := s.Runs.Tombstoned(ctx, o.OutputID); err != nil {
		return false, err
	}
	return true, nil
}
