// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// ErrRecordContended means the status record changed since it was read: another
// agent reserved, or someone deleted or created the record. Nothing was reserved;
// read the record again.
var ErrRecordContended = errors.New("the status record changed since it was read")

// StatusRecords reserves status sequences in the cell's EnvironmentStatusRecords
// (formal/delivery/StatusEmission.tla, Reserve). Two agents can run at once around a
// change of leader, so a reservation is an update conditional on the record that was
// read: its UID and resourceVersion. A record is created only where none was read,
// and starts at 1; it is never deleted by the agent.
type StatusRecords struct {
	// Reader reads records from the API server, never from a cache.
	Reader client.Reader
	// Writer creates and updates them.
	Writer client.Client
	// Namespace is the platform namespace, where the records live.
	Namespace string
	// CellID is this cell's ID, written into a record the agent creates.
	CellID string
}

// Reservation is one sequence reserved under one record.
type Reservation struct {
	RecordUID types.UID
	Seq       int64
}

// Read returns the environment's record, or nil when it has none.
func (s StatusRecords) Read(ctx context.Context, environmentUID string) (*loopruntimev1.EnvironmentStatusRecord, error) {
	rec := &loopruntimev1.EnvironmentStatusRecord{}
	err := s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: environmentUID}, rec)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the status record of environment %s: %w", environmentUID, err)
	}
	return rec, nil
}

// Reserve reserves the sequence after the one read: an update of the record read,
// which the API server refuses if the record is another one or changed since, or,
// when no record was read, the creation of one at 1, which it refuses if one exists.
// A refusal is ErrRecordContended.
func (s StatusRecords) Reserve(ctx context.Context, environmentUID string, read *loopruntimev1.EnvironmentStatusRecord) (Reservation, error) {
	if read == nil {
		rec := &loopruntimev1.EnvironmentStatusRecord{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: environmentUID},
			Spec:       loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: environmentUID, CellID: s.CellID, Sequence: 1},
		}
		if err := s.Writer.Create(ctx, rec); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return Reservation{}, ErrRecordContended
			}
			return Reservation{}, fmt.Errorf("create the status record of environment %s: %w", environmentUID, err)
		}
		return Reservation{RecordUID: rec.UID, Seq: 1}, nil
	}
	if read.UID == "" || read.ResourceVersion == "" {
		return Reservation{}, fmt.Errorf("reserve on the status record of environment %s: the record read has no UID or resourceVersion", environmentUID)
	}
	next := read.DeepCopy()
	next.Spec.Sequence++
	// The update carries the UID and resourceVersion read: the API server applies it
	// only to that record at that version.
	if err := s.Writer.Update(ctx, next); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return Reservation{}, ErrRecordContended
		}
		return Reservation{}, fmt.Errorf("reserve on the status record of environment %s: %w", environmentUID, err)
	}
	return Reservation{RecordUID: next.UID, Seq: next.Spec.Sequence}, nil
}
