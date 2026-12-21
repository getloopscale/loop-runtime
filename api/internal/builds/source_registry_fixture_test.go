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

func (x everySourceRecorded) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context) error) error {
	if err := store(ctx); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (everySourceRecorded) recordArchive(context.Context, string, string, sourcearchive.Record) error {
	return nil
}

func (everySourceRecorded) Lookup(context.Context, string, string) (sourcearchive.Record, error) {
	return sourcearchive.Record{
		Archive: sourcearchive.Archive{Digest: strings.Repeat("f", 64), Size: 2048},
		Origin:  sourcearchive.OriginUpload,
	}, nil
}
