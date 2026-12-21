// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"context"
	"log/slog"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// bundlePublisher turns a bundle that passed the wire contract into the
// tenant's canonical source archive: packed through the safe extractor, stored
// in object storage under its digest, and recorded so a deploy of the id it
// answers resolves to that archive. Each failure comes back as the typed error
// the handler renders; the handler only decodes, authorizes and answers.
type bundlePublisher struct {
	objects  ObjectUploader
	archives sourcearchive.Registry
	bucket   string
	limits   archive.Limits
}

// publish returns the source id the client deploys ("ch-" and the digest of the
// canonical archive, so one tree always answers one id) and the archive itself.
func (p bundlePublisher) publish(ctx context.Context, tenantID string, bundle *os.File) (string, sourcearchive.Archive, *loopruntimeerrors.LoopRuntimeError) {
	got, err := sourcearchive.Stage(ctx, p.objects, p.bucket, tenantID, bundle, 0, p.limits)
	if err != nil {
		if sourcearchive.Refused(err) {
			slog.Info("source upload refused", "team_id", tenantID, "error", err)
			return "", sourcearchive.Archive{}, loopruntimeerrors.ErrSourceArchiveRejected
		}
		slog.Error("source upload: staging the archive failed", "team_id", tenantID, "error", err)
		return "", sourcearchive.Archive{}, loopruntimeerrors.ErrSourceUploadFailed
	}
	ref := sourcearchive.UploadRef(got.Digest)
	if err := p.archives.Record(ctx, tenantID, ref, sourcearchive.Record{Archive: got, Origin: sourcearchive.OriginUpload}); err != nil {
		slog.Error("source upload: recording the archive failed", "team_id", tenantID, "ref", ref, "error", err)
		return "", sourcearchive.Archive{}, loopruntimeerrors.ErrSourceUploadFailed
	}
	return ref, got, nil
}
