// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sbom

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// fakeImages holds the pending images, what each settled to, and the calls in order.
type fakeImages struct {
	pending map[string]store.SBOMImage // by digest
	ready   map[string]store.SBOM      // an SBOM a row of the image already has
	settled map[string]string          // ready:<key> or failed:<reason>
	calls   *[]string
}

func (f *fakeImages) PendingImages(context.Context, int) ([]store.SBOMImage, error) {
	out := make([]store.SBOMImage, 0, len(f.pending))
	for _, img := range f.pending {
		out = append(out, img)
	}
	return out, nil
}

func (f *fakeImages) ReadySBOM(_ context.Context, img store.SBOMImage) (store.SBOM, bool, error) {
	s, ok := f.ready[img.Digest]
	return s, ok, nil
}

func (f *fakeImages) MarkReady(_ context.Context, img store.SBOMImage, s store.SBOM) (int64, error) {
	*f.calls = append(*f.calls, "ready "+img.Digest)
	if _, ok := f.pending[img.Digest]; !ok {
		return 0, nil
	}
	delete(f.pending, img.Digest)
	f.settled[img.Digest] = "ready:" + s.S3Key
	return 1, nil
}

func (f *fakeImages) MarkFailed(_ context.Context, img store.SBOMImage, reason string) (int64, error) {
	*f.calls = append(*f.calls, "failed "+img.Digest)
	if _, ok := f.pending[img.Digest]; !ok {
		return 0, nil
	}
	delete(f.pending, img.Digest)
	f.settled[img.Digest] = "failed:" + reason
	return 1, nil
}

func (f *fakeImages) CountAttempt(_ context.Context, img store.SBOMImage, seen int) (bool, error) {
	*f.calls = append(*f.calls, fmt.Sprintf("count %s %d", img.Digest, seen))
	p, ok := f.pending[img.Digest]
	if !ok || p.Attempts != seen {
		return false, nil
	}
	p.Attempts++
	f.pending[img.Digest] = p
	return true, nil
}

// fakeScans is a build cluster's scans by name.
type fakeScans struct {
	scans     map[string]argo.SBOMScanResult
	refs      map[string]argo.SBOMScanRef
	submitted []argo.SBOMScan
	deleteErr error
	calls     *[]string
}

func (f *fakeScans) SubmitSBOMScan(_ context.Context, s argo.SBOMScan) error {
	*f.calls = append(*f.calls, "submit "+s.Name())
	f.submitted = append(f.submitted, s)
	if _, ok := f.scans[s.Name()]; !ok {
		f.scans[s.Name()] = argo.SBOMScanResult{State: argo.SBOMScanRunning}
		f.refs[s.Name()] = argo.SBOMScanRef{Name: s.Name(), ImageKey: s.ImageKey(), Attempt: s.Attempt}
	}
	return nil
}

func (f *fakeScans) SBOMScanResult(_ context.Context, name string) (argo.SBOMScanResult, error) {
	if r, ok := f.scans[name]; ok {
		return r, nil
	}
	return argo.SBOMScanResult{State: argo.SBOMScanAbsent}, nil
}

func (f *fakeScans) DeleteSBOMScan(_ context.Context, name string) error {
	*f.calls = append(*f.calls, "delete "+name)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.scans, name)
	delete(f.refs, name)
	return nil
}

func (f *fakeScans) SBOMScans(context.Context) ([]argo.SBOMScanRef, error) {
	out := make([]argo.SBOMScanRef, 0, len(f.refs))
	for _, r := range f.refs {
		out = append(out, r)
	}
	return out, nil
}

type fakeCredentials struct{ tenants []string }

func (f *fakeCredentials) PushCredential(_ context.Context, tenant string) ([]byte, error) {
	f.tenants = append(f.tenants, tenant)
	return []byte(`{"auths":{}}`), nil
}

const digest = "sha256:0123"

func pendingImage(attempts int) store.SBOMImage {
	return store.SBOMImage{TenantID: "tn-acme", ProjectRef: "proj-0a1b2c3d", AppName: "api", Digest: digest, Attempts: attempts}
}

func scanOf(img store.SBOMImage) argo.SBOMScan {
	return argo.SBOMScan{TenantID: img.TenantID, ProjectRef: naming.ProjectRef(img.ProjectRef), AppName: img.AppName, Digest: img.Digest, Attempt: img.Attempts}
}

type harness struct {
	r      *Reconciler
	images *fakeImages
	scans  *fakeScans
	creds  *fakeCredentials
	calls  []string
}

func newHarness(t *testing.T, imgs ...store.SBOMImage) *harness {
	t.Helper()
	h := &harness{}
	h.images = &fakeImages{pending: map[string]store.SBOMImage{}, ready: map[string]store.SBOM{}, settled: map[string]string{}, calls: &h.calls}
	for _, img := range imgs {
		h.images.pending[img.Digest] = img
	}
	h.scans = &fakeScans{scans: map[string]argo.SBOMScanResult{}, refs: map[string]argo.SBOMScanRef{}, calls: &h.calls}
	h.creds = &fakeCredentials{}
	h.r = &Reconciler{Store: h.images, Scans: h.scans, Credentials: h.creds,
		Registry: naming.TenantRegistry{Host: "registry.test", Prefix: "loop-runtime-tenants"},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil))}
	return h
}

func (h *harness) pass(t *testing.T) {
	t.Helper()
	if err := h.r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A pending image with no scan gets one, of its tenant's repository with its tenant's
// credential, and only one while it runs.
func TestAPendingImageGetsOneScanOfItsOwnRepository(t *testing.T) {
	h := newHarness(t, pendingImage(0))
	h.pass(t)
	h.pass(t)
	if len(h.scans.submitted) != 1 {
		t.Fatalf("%d scans submitted over two passes, want 1: %v", len(h.scans.submitted), h.calls)
	}
	s := h.scans.submitted[0]
	if s.Repository != "registry.test/loop-runtime-tenants/tn-acme/proj-0a1b2c3d/api" || s.Digest != digest || s.Attempt != 0 || len(s.RegistryConfig) == 0 {
		t.Errorf("scan = %+v", s.Repository)
	}
	if len(h.creds.tenants) != 1 || h.creds.tenants[0] != "tn-acme" {
		t.Errorf("credentials asked for %v, want tn-acme once", h.creds.tenants)
	}
}

// A scan that succeeded gives the image's rows its SBOM, and is deleted only after: a scan is
// never gone while its answer is unwritten.
func TestASucceededScanIsRecordedBeforeItIsDeleted(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	name := scanOf(img).Name()
	h.scans.scans[name] = argo.SBOMScanResult{State: argo.SBOMScanSucceeded, S3Key: "sbom/k.cdx.json", Format: "cyclonedx-json", ComponentCount: 9}
	h.pass(t)
	if h.images.settled[digest] != "ready:sbom/k.cdx.json" {
		t.Fatalf("the image settled %q", h.images.settled[digest])
	}
	ready, deleted := indexOf(h.calls, "ready "+digest), indexOf(h.calls, "delete "+name)
	if ready < 0 || deleted < 0 || ready > deleted {
		t.Errorf("calls %v: want the SBOM recorded, then the scan deleted", h.calls)
	}
}

// When the answer cannot be written, the scan stays for the next pass.
func TestAScanWhoseAnswerWasNotWrittenIsKept(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	name := scanOf(img).Name()
	h.scans.scans[name] = argo.SBOMScanResult{State: argo.SBOMScanSucceeded, S3Key: "sbom/k.cdx.json", Format: "cyclonedx-json", ComponentCount: 9}
	h.r.Store = failingReady{h.images}
	if err := h.r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if indexOf(h.calls, "delete "+name) >= 0 {
		t.Errorf("the scan was deleted with its answer unwritten: %v", h.calls)
	}
}

type failingReady struct{ *fakeImages }

func (failingReady) MarkReady(context.Context, store.SBOMImage, store.SBOM) (int64, error) {
	return 0, errors.New("connection lost")
}

// An image with a ready row elsewhere, a release that reused it, takes that SBOM without a scan.
func TestAnImageWithAReadyRowTakesItsSBOMWithoutAScan(t *testing.T) {
	h := newHarness(t, pendingImage(0))
	h.images.ready[digest] = store.SBOM{S3Key: "sbom/earlier.cdx.json", Format: "cyclonedx-json", ComponentCount: 3}
	h.pass(t)
	if h.images.settled[digest] != "ready:sbom/earlier.cdx.json" || len(h.scans.submitted) != 0 {
		t.Errorf("settled %q with %d scans", h.images.settled[digest], len(h.scans.submitted))
	}
}

// The registry no longer holding the image is a final answer: its rows fail at once.
func TestAnImageTheRegistryNoLongerHoldsFails(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	h.scans.scans[scanOf(img).Name()] = argo.SBOMScanResult{State: argo.SBOMScanImageGone}
	h.pass(t)
	if got := h.images.settled[digest]; !strings.HasPrefix(got, "failed:") || !strings.Contains(got, "no longer holds") {
		t.Errorf("settled %q", got)
	}
}

// A scan that failed otherwise is counted and tried again under the next attempt's name, and
// the image fails with the last scan's message after MaxAttempts.
func TestAFailedScanIsTriedAgainUntilMaxAttempts(t *testing.T) {
	h := newHarness(t, pendingImage(0))
	for attempt := 0; attempt < MaxAttempts; attempt++ {
		h.pass(t) // submits this attempt
		img := pendingImage(attempt)
		name := scanOf(img).Name()
		if _, ok := h.scans.scans[name]; !ok {
			t.Fatalf("attempt %d was not submitted: %v", attempt, h.calls)
		}
		h.scans.scans[name] = argo.SBOMScanResult{State: argo.SBOMScanFailed, Message: fmt.Sprintf("401 on attempt %d", attempt)}
		h.pass(t) // reads the failure
	}
	got := h.images.settled[digest]
	if !strings.HasPrefix(got, "failed:") || !strings.Contains(got, "401 on attempt 2") {
		t.Errorf("after %d failed scans the image settled %q", MaxAttempts, got)
	}
	if len(h.scans.scans) != 0 {
		t.Errorf("scans left: %v", h.scans.scans)
	}
}

// A pass that counted an attempt but could not delete its scan leaves a scan of a past
// attempt; the next pass deletes it and starts the current one.
func TestAScanOfAPastAttemptIsDeletedAndTheCurrentOneStarts(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	old := scanOf(img).Name()
	h.scans.scans[old] = argo.SBOMScanResult{State: argo.SBOMScanFailed, Message: "401"}
	h.scans.refs[old] = argo.SBOMScanRef{Name: old, ImageKey: scanOf(img).ImageKey(), Attempt: 0}
	h.scans.deleteErr = errors.New("api server unavailable")
	_ = h.r.Pass(context.Background())
	if h.images.pending[digest].Attempts != 1 {
		t.Fatalf("the failed attempt was not counted: %v", h.calls)
	}
	h.scans.deleteErr = nil
	h.pass(t)
	if _, ok := h.scans.scans[old]; ok {
		t.Errorf("the scan of attempt 0 is still there: %v", h.calls)
	}
	if _, ok := h.scans.scans[scanOf(pendingImage(1)).Name()]; !ok {
		t.Errorf("attempt 1 was not started: %v", h.calls)
	}
}

// The sweep deletes scans of no pending image, and keeps the current attempt's.
func TestTheSweepDeletesOnlyScansNoPendingImageNeeds(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	current := scanOf(img)
	h.scans.scans[current.Name()] = argo.SBOMScanResult{State: argo.SBOMScanRunning}
	h.scans.refs[current.Name()] = argo.SBOMScanRef{Name: current.Name(), ImageKey: current.ImageKey(), Attempt: 0}
	h.scans.refs["loop-runtime-sbom-orphan-0"] = argo.SBOMScanRef{Name: "loop-runtime-sbom-orphan-0", ImageKey: "orphan", Attempt: 0}
	h.pass(t)
	if _, ok := h.scans.refs["loop-runtime-sbom-orphan-0"]; ok {
		t.Error("the scan of no pending image was kept")
	}
	if _, ok := h.scans.refs[current.Name()]; !ok {
		t.Error("the current scan was deleted")
	}
}

// A full page may leave pending images out: the sweep does not run, or it would delete their
// scans.
func TestAFullPageDeletesNoScan(t *testing.T) {
	var imgs []store.SBOMImage
	for i := 0; i < pageSize; i++ {
		img := pendingImage(0)
		img.Digest = fmt.Sprintf("sha256:%04d", i)
		imgs = append(imgs, img)
	}
	h := newHarness(t, imgs...)
	h.scans.refs["loop-runtime-sbom-beyond-0"] = argo.SBOMScanRef{Name: "loop-runtime-sbom-beyond-0", ImageKey: "beyond", Attempt: 0}
	h.pass(t)
	if _, ok := h.scans.refs["loop-runtime-sbom-beyond-0"]; !ok {
		t.Error("a full page deleted a scan of an image it did not see")
	}
}

// A release of a build that names no project row has no repository: it fails, with no scan.
func TestAnImageWithNoProjectRowFails(t *testing.T) {
	img := pendingImage(0)
	img.ProjectRef = ""
	h := newHarness(t, img)
	h.pass(t)
	if got := h.images.settled[digest]; !strings.Contains(got, "no project row") || len(h.scans.submitted) != 0 {
		t.Errorf("settled %q with %d scans", got, len(h.scans.submitted))
	}
}

// The image of a project being deleted fails with no scan: its repository is going away,
// and a scan of it would only be refused and retried. A scan already started for it is
// deleted, with no attempt counted.
func TestAnImageOfAProjectBeingDeletedFailsWithoutAScan(t *testing.T) {
	for name, scan := range map[string]*argo.SBOMScanResult{
		"no scan yet":    nil,
		"a scan running": {State: argo.SBOMScanRunning},
		"a scan refused": {State: argo.SBOMScanFailed, Message: "UNAUTHORIZED: authentication required"},
	} {
		t.Run(name, func(t *testing.T) {
			img := pendingImage(0)
			img.ProjectDeleting = true
			h := newHarness(t, img)
			failed, deleted := testutil.ToFloat64(SBOMsTotal.WithLabelValues("failed")), testutil.ToFloat64(SBOMsTotal.WithLabelValues("project_deleted"))
			if scan != nil {
				h.scans.scans[scanOf(img).Name()] = *scan
				h.scans.refs[scanOf(img).Name()] = argo.SBOMScanRef{Name: scanOf(img).Name(), ImageKey: scanOf(img).ImageKey(), Attempt: 0}
			}
			h.pass(t)
			if got := h.images.settled[digest]; !strings.Contains(got, "being deleted") {
				t.Errorf("settled %q, want a failure that names the project's deletion", got)
			}
			if len(h.scans.submitted) != 0 || len(h.creds.tenants) != 0 {
				t.Errorf("%d scans submitted with %d credentials, want none", len(h.scans.submitted), len(h.creds.tenants))
			}
			if len(h.scans.scans) != 0 {
				t.Errorf("scans left %v, want none", h.scans.scans)
			}
			for _, c := range h.calls {
				if strings.HasPrefix(c, "count ") {
					t.Errorf("an attempt was counted: %v", h.calls)
				}
			}
			// Not an SBOM failure: counted apart, so a rate of failed SBOMs does not include it.
			if got := testutil.ToFloat64(SBOMsTotal.WithLabelValues("failed")) - failed; got != 0 {
				t.Errorf("counted %v as failed, want 0", got)
			}
			if got := testutil.ToFloat64(SBOMsTotal.WithLabelValues("project_deleted")) - deleted; got != 1 {
				t.Errorf("counted %v as project_deleted, want 1", got)
			}
		})
	}
}

func indexOf(calls []string, call string) int {
	for i, c := range calls {
		if c == call {
			return i
		}
	}
	return -1
}

// The alert on a stuck reconciler reads how long the oldest pending SBOM has waited.
func TestAPassReportsHowLongTheOldestPendingSBOMHasWaited(t *testing.T) {
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	older, newer := pendingImage(0), pendingImage(0)
	older.Digest, older.PendingSince = "sha256:old", now.Add(-20*time.Minute)
	newer.Digest, newer.PendingSince = "sha256:new", now.Add(-time.Minute)
	h := newHarness(t, older, newer)
	h.r.Now = func() time.Time { return now }
	h.pass(t)
	if got := testutil.ToFloat64(OldestPendingSeconds); got != 1200 {
		t.Errorf("oldest pending = %v s, want 1200", got)
	}
	h.images.pending = map[string]store.SBOMImage{}
	h.pass(t)
	if got := testutil.ToFloat64(OldestPendingSeconds); got != 0 {
		t.Errorf("with nothing pending the oldest = %v s, want 0", got)
	}
}

// A stranded scan is deleted without counting an attempt, and the next pass submits it again.
func TestAStrandedScanIsSubmittedAgainWithoutCountingAnAttempt(t *testing.T) {
	img := pendingImage(0)
	h := newHarness(t, img)
	name := scanOf(img).Name()
	h.scans.scans[name] = argo.SBOMScanResult{State: argo.SBOMScanStranded}
	h.pass(t)
	if _, ok := h.scans.scans[name]; ok {
		t.Fatalf("the stranded scan is still there: %v", h.calls)
	}
	h.pass(t)
	if len(h.scans.submitted) != 1 || h.scans.submitted[0].Attempt != 0 || h.images.pending[digest].Attempts != 0 {
		t.Errorf("after a stranded scan: submitted %+v, attempts %d; want attempt 0 again", h.scans.submitted, h.images.pending[digest].Attempts)
	}
}
