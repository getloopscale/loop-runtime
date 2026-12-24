// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"context"
	"errors"
	"log/slog"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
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
// The archive is published through the registry: its reference resolves only
// once the object is stored, under the lock the collector takes.
func (p bundlePublisher) publish(ctx context.Context, tenantID string, bundle *os.File, prov provenance) (string, sourcearchive.Archive, *uploadRejection) {
	packed, err := sourcearchive.Pack(bundle, 0, p.limits)
	if err != nil {
		if sourcearchive.Refused(err) {
			slog.Info("source upload refused", "team_id", tenantID, "error", err)
			return "", sourcearchive.Archive{}, &uploadRejection{err: loopruntimeerrors.ErrSourceArchiveRejected}
		}
		slog.Error("source upload: packing the archive failed", "team_id", tenantID, "error", err)
		return "", sourcearchive.Archive{}, &uploadRejection{err: loopruntimeerrors.ErrSourceUploadFailed}
	}
	defer packed.Close()
	if rej := checkDescriptor(packed.Tree); rej != nil {
		slog.Info("source upload refused: invalid descriptor", "team_id", tenantID, "error", rej.err)
		return "", sourcearchive.Archive{}, rej
	}
	ref := sourcearchive.UploadRef(packed.Digest)
	rec := sourcearchive.Record{Archive: packed.Archive, Origin: sourcearchive.OriginUpload, CommitSHA: prov.commit, TreeModified: prov.treeModified}
	if err := p.archives.Publish(ctx, tenantID, ref, rec, func(ctx context.Context, key string) error {
		return packed.Upload(ctx, p.objects, p.bucket, key)
	}); err != nil {
		slog.Error("source upload: publishing the archive failed", "team_id", tenantID, "ref", ref, "error", err)
		return "", sourcearchive.Archive{}, &uploadRejection{err: loopruntimeerrors.ErrSourceUploadFailed}
	}
	return ref, packed.Archive, nil
}

// checkDescriptor applies to an uploaded tree the rule a push from GitHub applies
// (github.DeployDescriptorIn, #1375): a loopscale.yaml or loopzero.yaml at its
// root that a push would refuse is refused here, with each problem as a field
// error, before anything is stored. A tree with none deploys from its
// services.json alone.
func checkDescriptor(tree string) *uploadRejection {
	_, err := github.DeployDescriptorIn(tree)
	if err == nil || errors.Is(err, github.ErrNoDeployDescriptor) {
		return nil
	}
	var invalid *github.InvalidDeployDescriptorError
	if !errors.As(err, &invalid) {
		slog.Error("source upload: reading the descriptor failed", "error", err)
		return &uploadRejection{err: loopruntimeerrors.ErrSourceUploadFailed}
	}
	rej := &uploadRejection{err: loopruntimeerrors.NewInvalidDeployDescriptor(invalid.Error())}
	for _, p := range invalid.Problems {
		field := p.Field
		if field == "" {
			field = invalid.Path
		}
		rej.fields = append(rej.fields, errorshttp.FieldError{Field: field, Message: p.Message})
	}
	return rej
}
