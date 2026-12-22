// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// everySourceRecorded resolves every reference to one archive, for the tests of
// this package that are about other parts of a submission.
type everySourceRecorded struct{}

func (x everySourceRecorded) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (everySourceRecorded) recordArchive(context.Context, string, string, sourcearchive.Record) error {
	return nil
}

func (everySourceRecorded) Lookup(context.Context, string, string) (sourcearchive.Record, error) {
	return sourcearchive.Record{
		Archive:  sourcearchive.Archive{Digest: strings.Repeat("f", 64), Size: 2048},
		Origin:   sourcearchive.OriginUpload,
		ObjectID: "00000000-0000-4000-8000-000000000001",
	}, nil
}
