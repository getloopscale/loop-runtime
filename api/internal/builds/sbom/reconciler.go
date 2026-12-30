// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package sbom makes the SBOM of every image a release runs, after its build completed. A
// build completes once its images are signed and records each release app row as pending
// (migration 000120); this reconciler is the only one that starts a scan, so a crash between
// the release's commit and a scan loses nothing.
//
// Its unit of work is the image (tenant, project row, app, digest), not the release row:
// every row of an image moves together, so a release that reused an image gets the same
// SBOM whichever of the two was written first. Each pass, for each image with a pending row:
//
//   - an image of a project being deleted fails, with no scan;
//   - a row of the image that already has an SBOM gives it to the others;
//   - otherwise the scan of the image's current attempt is read: absent, it is submitted;
//     succeeded, the rows get its SBOM; the image gone, they fail; failed otherwise, the
//     attempt is counted and the next one starts, until MaxAttempts.
//
// The answer is written before the scan is deleted, so a scan is never gone while its
// answer is unwritten. A scan of no image still pending, or of an attempt past, is deleted.
// Every write is conditional on the rows still being pending, and counting an attempt is a
// compare and set on the attempt seen, so two API replicas running this together write each
// answer and count each attempt once. No time decides anything: the interval only paces it.
package sbom

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// MaxAttempts is how many scans of an image may fail for a reason other than the image
// being gone before its rows fail with the last scan's message.
const MaxAttempts = 3

// pageSize bounds the images one pass looks at.
const pageSize = 50

// SBOMsTotal counts the SBOMs the reconciler settled, by result.
var SBOMsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_sbom_total",
	Help: "SBOMs of release images the SBOM reconciler settled, by result (ready, copied, failed, project_deleted).",
}, []string{"result"})

// PendingImages is the number of images with a pending SBOM the last pass saw.
var PendingImages = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "loop_runtime_sbom_pending_images",
	Help: "Images with a pending SBOM, as the last pass of the SBOM reconciler saw them (at most one page).",
})

// OldestPendingSeconds is how long the oldest pending SBOM the last pass saw has waited, 0
// with none: the alert on a stuck reconciler reads it.
var OldestPendingSeconds = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "loop_runtime_sbom_oldest_pending_seconds",
	Help: "Seconds the oldest pending SBOM of a release image has waited, as the last pass of the SBOM reconciler saw it.",
})

// Store is where the SBOM status of release rows is read and moved (store.SBOMImageStore).
type Store interface {
	PendingImages(ctx context.Context, maxImages int) ([]store.SBOMImage, error)
	ReadySBOM(ctx context.Context, img store.SBOMImage) (store.SBOM, bool, error)
	MarkReady(ctx context.Context, img store.SBOMImage, sbom store.SBOM) (int64, error)
	MarkFailed(ctx context.Context, img store.SBOMImage, reason string) (int64, error)
	CountAttempt(ctx context.Context, img store.SBOMImage, seen int) (bool, error)
}

// Scans runs the scans (argo.WorkflowSubmitter).
type Scans interface {
	SubmitSBOMScan(ctx context.Context, scan argo.SBOMScan) error
	SBOMScanResult(ctx context.Context, name string) (argo.SBOMScanResult, error)
	DeleteSBOMScan(ctx context.Context, name string) error
	SBOMScans(ctx context.Context) ([]argo.SBOMScanRef, error)
}

// Credentials gives a registry credential of a tenant, as a Docker config.json.
type Credentials interface {
	PushCredential(ctx context.Context, tenant string) ([]byte, error)
}

// Reconciler settles the SBOM of every image with a pending row.
type Reconciler struct {
	Store       Store
	Scans       Scans
	Credentials Credentials
	Registry    naming.TenantRegistry
	Interval    time.Duration
	Logger      *slog.Logger
	// Now is the clock the oldest wait is measured with; nil is time.Now.
	Now func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

// oldestWait is how long the longest waiting image has waited, in seconds.
func oldestWait(images []store.SBOMImage, now time.Time) float64 {
	oldest := 0.0
	for _, img := range images {
		if img.PendingSince.IsZero() {
			continue
		}
		oldest = max(oldest, now.Sub(img.PendingSince).Seconds())
	}
	return oldest
}

// Start runs a pass every Interval until ctx ends.
func (r *Reconciler) Start(ctx context.Context) {
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			r.Logger.Error("sbom reconciler: pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass settles what it can of one page of pending images and deletes the scans no image
// needs. An error of one image is logged and the pass goes on with the next.
func (r *Reconciler) Pass(ctx context.Context) error {
	images, err := r.Store.PendingImages(ctx, pageSize)
	if err != nil {
		return err
	}
	PendingImages.Set(float64(len(images)))
	OldestPendingSeconds.Set(oldestWait(images, r.now()))
	current := make(map[string]int, len(images))
	for _, img := range images {
		key, attempt, err := r.settle(ctx, img)
		if err != nil {
			r.Logger.Error("sbom reconciler: image not settled", "tenant", img.TenantID, "project_ref", img.ProjectRef,
				"app", img.AppName, "digest", img.Digest, "error", err)
		}
		if key != "" {
			current[key] = attempt
		}
	}
	// A full page may leave pending images out, and their scans would look unneeded.
	if len(images) == pageSize {
		return nil
	}
	return r.sweep(ctx, current)
}

// settle moves one image as far as it can go now. It returns the image key and attempt of
// the scan the image still needs, or an empty key when it needs none.
func (r *Reconciler) settle(ctx context.Context, img store.SBOMImage) (string, int, error) {
	if img.ProjectRef == "" {
		return "", 0, r.fail(ctx, img, "the build of this release names no project row, so its image has no repository to scan")
	}
	if img.ProjectDeleting {
		// The deletion removes the image's repository before the project row, so a scan now
		// is refused, not answered "gone" (#1966). A scan of the current attempt is deleted
		// with no attempt counted; one of a past attempt is the sweep's.
		// The row reads failed, the one final state without an SBOM, but the metric counts it
		// apart: no scan failed.
		if _, err := r.Store.MarkFailed(ctx, img, "the project of this image is being deleted, and its repository with it"); err != nil {
			return "", 0, err
		}
		SBOMsTotal.WithLabelValues("project_deleted").Inc()
		return "", 0, r.Scans.DeleteSBOMScan(ctx, argo.SBOMScan{TenantID: img.TenantID, ProjectRef: naming.ProjectRef(img.ProjectRef),
			AppName: img.AppName, Digest: img.Digest, Attempt: img.Attempts}.Name())
	}
	if sbom, ok, err := r.Store.ReadySBOM(ctx, img); err != nil {
		return "", 0, err
	} else if ok {
		if _, err := r.Store.MarkReady(ctx, img, sbom); err != nil {
			return "", 0, err
		}
		SBOMsTotal.WithLabelValues("copied").Inc()
		return "", 0, nil
	}
	scan := argo.SBOMScan{TenantID: img.TenantID, ProjectRef: naming.ProjectRef(img.ProjectRef), AppName: img.AppName, Digest: img.Digest, Attempt: img.Attempts}
	key := scan.ImageKey()
	result, err := r.Scans.SBOMScanResult(ctx, scan.Name())
	if err != nil {
		return key, img.Attempts, err
	}
	switch result.State {
	case argo.SBOMScanAbsent:
		return key, img.Attempts, r.submit(ctx, scan)
	case argo.SBOMScanRunning:
		return key, img.Attempts, nil
	case argo.SBOMScanStranded:
		// Not the scan's failure: no attempt is counted, and the next pass submits it again.
		return key, img.Attempts, r.Scans.DeleteSBOMScan(ctx, scan.Name())
	case argo.SBOMScanSucceeded:
		if _, err := r.Store.MarkReady(ctx, img, store.SBOM{S3Key: result.S3Key, Format: result.Format, ComponentCount: result.ComponentCount}); err != nil {
			return key, img.Attempts, err
		}
		SBOMsTotal.WithLabelValues("ready").Inc()
		return "", 0, r.Scans.DeleteSBOMScan(ctx, scan.Name())
	case argo.SBOMScanImageGone:
		if err := r.fail(ctx, img, "the registry no longer holds this image"); err != nil {
			return key, img.Attempts, err
		}
		return "", 0, r.Scans.DeleteSBOMScan(ctx, scan.Name())
	default:
		if img.Attempts+1 >= MaxAttempts {
			if err := r.fail(ctx, img, fmt.Sprintf("%d scans of this image failed; the last one: %s", MaxAttempts, result.Message)); err != nil {
				return key, img.Attempts, err
			}
			return "", 0, r.Scans.DeleteSBOMScan(ctx, scan.Name())
		}
		// The attempt is counted before its scan goes: a crash between the two leaves a scan
		// of a past attempt, which the sweep deletes.
		if _, err := r.Store.CountAttempt(ctx, img, img.Attempts); err != nil {
			return key, img.Attempts, err
		}
		next := scan
		next.Attempt = img.Attempts + 1
		return next.ImageKey(), next.Attempt, r.Scans.DeleteSBOMScan(ctx, scan.Name())
	}
}

func (r *Reconciler) submit(ctx context.Context, scan argo.SBOMScan) error {
	image, err := r.Registry.Image(scan.TenantID, scan.ProjectRef, scan.AppName)
	if err != nil {
		return fmt.Errorf("the repository of %s/%s/%s: %w", scan.TenantID, scan.ProjectRef, scan.AppName, err)
	}
	scan.Repository = image.Host + "/" + image.Repository
	credential, err := r.Credentials.PushCredential(ctx, scan.TenantID)
	if err != nil {
		return fmt.Errorf("a registry credential of %s: %w", scan.TenantID, err)
	}
	scan.RegistryConfig = credential
	return r.Scans.SubmitSBOMScan(ctx, scan)
}

func (r *Reconciler) fail(ctx context.Context, img store.SBOMImage, reason string) error {
	if _, err := r.Store.MarkFailed(ctx, img, reason); err != nil {
		return err
	}
	SBOMsTotal.WithLabelValues("failed").Inc()
	return nil
}

// sweep deletes every scan that is not the current attempt of an image still pending.
func (r *Reconciler) sweep(ctx context.Context, current map[string]int) error {
	refs, err := r.Scans.SBOMScans(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if attempt, ok := current[ref.ImageKey]; ok && attempt == ref.Attempt {
			continue
		}
		if err := r.Scans.DeleteSBOMScan(ctx, ref.Name); err != nil {
			return err
		}
	}
	return nil
}
