// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// status.confirmedRevision and status.candidateRevision restate the roots' record, so a
// reader of the release, such as a staging journey, sees which revision the cell confirmed
// without reading the record.

// revisionsOnTheWire reads the two fields as a client of the API server sees them, by
// their JSON names: 0 for a field the status does not hold.
func revisionsOnTheWire(t *testing.T, key types.NamespacedName) (confirmed, candidate int64) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(loopruntimev1.GroupVersion.WithKind("EnvironmentRelease"))
	if err := admin.Get(context.Background(), key, u); err != nil {
		t.Fatal(err)
	}
	confirmed, _, err := unstructured.NestedInt64(u.Object, "status", "confirmedRevision")
	if err != nil {
		t.Fatalf("status.confirmedRevision: %v", err)
	}
	candidate, _, err = unstructured.NestedInt64(u.Object, "status", "candidateRevision")
	if err != nil {
		t.Fatalf("status.candidateRevision: %v", err)
	}
	return confirmed, candidate
}

// passes runs the release's reconciler: pass runs one pass and fails on its error.
type passes struct {
	t   *testing.T
	r   *releaseapply.Reconciler
	key types.NamespacedName
}

func reconcilerFor(t *testing.T, f *effectsFixture) passes {
	t.Helper()
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(100)})
	if err != nil {
		t.Fatal(err)
	}
	return passes{t: t, r: r, key: f.key()}
}

func (p passes) once() error {
	_, err := p.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: p.key})
	return err
}

func (p passes) pass() {
	p.t.Helper()
	if err := p.once(); err != nil {
		p.t.Fatalf("reconcile: %v", err)
	}
}

// event runs the passes one watch event starts: the first, then each one the pass before
// asked for at once (NextStep), until a pass asks for none, or only for a later read of the
// health. No pass runs that the reconciler did not ask for at once, so a pass that leaves the
// status behind the record and asks for nothing shows.
func (p passes) event() {
	p.t.Helper()
	for range 50 {
		res, err := p.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: p.key})
		if err != nil {
			p.t.Fatalf("reconcile: %v", err)
		}
		if res.RequeueAfter != releaseapply.NextStep && !res.Requeue {
			return
		}
	}
	p.t.Fatal("the reconciler asked for 50 passes in a row on one event")
}

// created runs the passes of a new release: its creation, then the update of the finalizer
// the first pass adds, which the watch delivers.
func (p passes) created() {
	p.t.Helper()
	p.event()
	p.event()
}

// The status names the record's candidate once the record holds it, and the pass that
// confirms or gives the candidate up writes the record's new revisions on the status.
func TestTheStatusRestatesTheRevisionsOfTheRecord(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, imageA) }})
	p := reconcilerFor(t, f)
	want := func(step string, confirmed, candidate int64) {
		t.Helper()
		rec := f.record(t)
		if rec.Confirmed != confirmed || rec.Candidate != candidate {
			t.Fatalf("%s: record confirmed %d candidate %d, want %d and %d", step, rec.Confirmed, rec.Candidate, confirmed, candidate)
		}
		if c, k := revisionsOnTheWire(t, p.key); c != confirmed || k != candidate {
			t.Fatalf("%s: status confirmedRevision %d candidateRevision %d, want the record's %d and %d", step, c, k, confirmed, candidate)
		}
	}
	p.created()
	want("revision 1 prepared", 0, 1)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	// One pass: the one that confirms revision 1 also writes it on the status.
	p.pass()
	want("revision 1 confirmed", 1, 0)
	p.event()

	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, imageB))
	p.event()
	want("revision 2 prepared", 1, 2)
	f.recordOutcome(t, loopruntimev1.CandidateFailed)
	p.pass()
	want("revision 2 given up", 1, 0)
}

// A revision is on the status only once the record holds it: a confirmation the record
// refuses leaves the status naming the candidate, and no confirmed revision.
func TestTheStatusNeverNamesARevisionTheRecordDoesNotHold(t *testing.T) {
	f := effectsFor(t, faults{denyRoots: true})
	// The roots of revision 1 are refused: the record holds it as the candidate, and its
	// roots never become retained, so the record refuses to confirm it.
	if err := f.apply(t); err == nil {
		t.Fatal("apply wrote the roots the namespace refuses")
	}
	if rec := f.record(t); rec.Candidate != 1 {
		t.Fatalf("record candidate %d, want revision 1", rec.Candidate)
	}
	ctx := context.Background()
	if _, _, err := f.applier.Settle(ctx, read(t, f.key())); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if c, k := revisionsOnTheWire(t, f.key()); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want only the candidate 1 the record holds", c, k)
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	if _, _, err := f.applier.Settle(ctx, read(t, f.key())); err == nil {
		t.Fatal("settle confirmed a candidate whose roots are not retained")
	}
	if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 1 {
		t.Fatalf("record confirmed %d candidate %d, want the confirmation refused", rec.Confirmed, rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, f.key()); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d after the record refused the confirmation, want 0 and 1", c, k)
	}
}

// A revision that stalls in the pass that prepared it is named as the candidate by the
// stall's own write: no other pass follows a stall.
func TestAStallAfterThePreparationNamesTheCandidate(t *testing.T) {
	f := effectsFor(t, faults{})
	foreignObject(t, f, nil)
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
	if rec := f.record(t); rec.Candidate != 1 {
		t.Fatalf("record candidate %d, want revision 1 prepared before the stall", rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, f.key()); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d after the stall, want the record's candidate 1", c, k)
	}
}

// The status write after a confirmation can fail, or the operator can stop before it. The
// next pass writes the record's revisions before any effect: no effect the confirmation
// allowed goes out while the status still names the confirmed revision as the candidate.
func TestAStatusBehindTheRecordHoldsEveryEffect(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var refuseStatus atomic.Bool
	var f *effectsFixture
	f = effectsFor(t, faults{
		snapshot: func(ns string) []byte { return imageSnapshot(t, ns, imageA) },
		refuse: func(req *http.Request) error {
			if refuseStatus.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/environmentreleases/environment") {
				return errors.New("the release write was refused")
			}
			return nil
		},
	})
	p := reconcilerFor(t, f)
	p.created()
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	p.event()
	confirmed := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"]
	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, imageB))
	p.event()
	if got := stableBackend(t, f.release.Namespace); got != confirmed.Name {
		t.Fatalf("the stable route leads to %s while revision 2 is the candidate, want the confirmed %s", got, confirmed.Name)
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)

	refuseStatus.Store(true)
	if err := p.once(); err == nil {
		t.Fatal("the pass that confirmed revision 2 wrote its status through a refused connection")
	}
	refuseStatus.Store(false)
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want revision 2 confirmed before its status write", rec.Confirmed, rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 1 || k != 2 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want the refused write to have left 1 and 2", c, k)
	}

	before := len(f.sink.all())
	p.pass()
	for _, e := range f.inNamespace(before) {
		if e.Resource.Resource != "environmentreleases" {
			t.Fatalf("the pass that found the status behind the record wrote %s %s %s before the status", e.Verb, e.Resource.Resource, e.Name)
		}
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 2 || k != 0 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d after the next pass, want the record's 2 and none", c, k)
	}
	p.event()
	promoted := deploymentsByRoot(t, f.release.Namespace)["web-workload-r2"]
	if got := stableBackend(t, f.release.Namespace); promoted.Name == "" || got != promoted.Name {
		t.Fatalf("the stable route leads to %s once the status caught up, want revision 2's instance %s", got, promoted.Name)
	}
}

// applyCapture is a client that keeps the status apply it is asked for, and sends none.
type applyCapture struct {
	client.Client
	sent map[string]any
}

func (c *applyCapture) Status() client.SubResourceWriter { return statusApplyCapture{c} }

type statusApplyCapture struct {
	*applyCapture
}

func (w statusApplyCapture) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return errors.New("status create attempted")
}

func (w statusApplyCapture) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("status update attempted")
}

func (w statusApplyCapture) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("status patch attempted")
}

func (w statusApplyCapture) Apply(_ context.Context, obj runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &w.sent)
}

// The record's revisions count toward no status schema: the release that adds them writes
// them under schema 1, the newest a published release knows, and stamps schema 1.
func TestTheRecordsRevisionsCountTowardNoSchema(t *testing.T) {
	release := &loopruntimev1.EnvironmentRelease{}
	release.Name, release.Namespace = "environment", "app"
	status := loopruntimev1.EnvironmentReleaseStatus{Phase: loopruntimev1.ReleaseAccepted, ConfirmedRevision: 1, CandidateRevision: 2}
	c := &applyCapture{}
	if err := releaseapply.RecordStatusWith(context.Background(), c, release, status, releaseapply.FieldSince, 1); err != nil {
		t.Fatalf("record a status with the record's revisions under schema 1: %v", err)
	}
	got, _, _ := unstructured.NestedMap(c.sent, "status")
	if got["schemaVersion"] != float64(1) || got["confirmedRevision"] != float64(1) || got["candidateRevision"] != float64(2) {
		t.Fatalf("status sent %v, want schemaVersion 1 with confirmedRevision 1 and candidateRevision 2", got)
	}
}

// publishedFieldSince is the status field table of the newest published release of the
// operator, as genpublished recorded it in published_status_schemas.json.
func publishedFieldSince(t *testing.T) (string, map[string]int64) {
	t.Helper()
	raw, err := os.ReadFile("published_status_schemas.json")
	if err != nil {
		t.Fatal(err)
	}
	var releases []struct {
		Tag   string              `json:"tag"`
		Table map[string][]string `json:"table"`
	}
	if err := json.Unmarshal(raw, &releases); err != nil {
		t.Fatal(err)
	}
	for i := len(releases) - 1; i >= 0; i-- {
		if releases[i].Table == nil {
			continue
		}
		table, err := json.Marshal(releases[i].Table)
		if err != nil {
			t.Fatal(err)
		}
		since, err := releaseapply.ParseFieldSince(table)
		if err != nil {
			t.Fatal(err)
		}
		return releases[i].Tag, since
	}
	t.Fatal("published_status_schemas.json records no release with a status field table")
	return "", nil
}

// An operator that does not know the two fields, the newest published one, keeps operating
// on a release whose status holds them: it decodes the release into types without them and
// writes its status under the same field manager with the table it was released with. The
// write is not refused, it drops the two fields and nothing else, and the roots record is
// left as it was. The operator that knows them, rolled forward, writes them again before
// any effect.
func TestAnOperatorThatDoesNotKnowTheRestatedRevisionsKeepsOperating(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) }})
	p := reconcilerFor(t, f)
	p.created()
	if c, k := revisionsOnTheWire(t, p.key); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want the candidate 1 before the rollback", c, k)
	}
	recordBefore := f.record(t)

	tag, since := publishedFieldSince(t)
	for _, field := range []string{"confirmedRevision", "candidateRevision"} {
		if _, ok := since[field]; ok {
			t.Fatalf("release %s already knows %s: the test needs a release that does not", tag, field)
		}
	}
	held := read(t, p.key)
	// The older operator refuses a status stamped with a schema it does not know: the
	// restated revisions must not raise the stamp past its own.
	if known := releaseapply.KnownSchema(since); held.Status.SchemaVersion > known {
		t.Fatalf("status.schemaVersion %d with the restated revisions, and the operator of %s knows schema %d: it would refuse the release", held.Status.SchemaVersion, tag, known)
	}
	// What the older operator decodes: its types have no such fields.
	held.Status.ConfirmedRevision, held.Status.CandidateRevision = 0, 0
	st := stalledStatus(held, "OlderOperator")
	if err := releaseapply.RecordStatusWith(context.Background(), admin, held, st, since, 1); err != nil {
		t.Fatalf("the status write of the operator of %s on a release whose status holds the restated revisions: %v", tag, err)
	}
	after := stored(t, p.key)
	for _, field := range []string{"confirmedRevision", "candidateRevision"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(after.Object, "status", field); found {
			t.Errorf("status.%s kept after the write of an operator that does not know it, want it dropped with its manager's write", field)
		}
	}
	if got := read(t, p.key); got.Status.Intent == nil || got.Status.Intent.Revision != 1 || got.Status.SchemaVersion != 1 {
		t.Errorf("after the older operator's write: intent %+v, schemaVersion %d; want the intent of revision 1 kept, under schema 1", got.Status.Intent, got.Status.SchemaVersion)
	}
	if rec := f.record(t); !reflect.DeepEqual(rec, recordBefore) {
		t.Fatalf("the roots record changed under the older operator's write: %+v, before %+v", rec, recordBefore)
	}

	// Rolled forward: the first pass restates the record and writes nothing else.
	before := len(f.sink.all())
	p.pass()
	for _, e := range f.inNamespace(before) {
		if e.Resource.Resource != "environmentreleases" {
			t.Fatalf("the first pass after the roll forward wrote %s %s %s before the restated revisions", e.Verb, e.Resource.Resource, e.Name)
		}
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d after the roll forward, want the record's 0 and 1", c, k)
	}
}

// A revision with no component to certify (the fixture's snapshot holds no workload root) is
// named on the status by the pass that prepares it, as one with components is.
func TestARevisionWithNoComponentIsNamedByThePassThatPreparesIt(t *testing.T) {
	f := effectsFor(t, faults{})
	p := reconcilerFor(t, f)
	p.created()
	if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 1 {
		t.Fatalf("record confirmed %d candidate %d, want revision 1 prepared", rec.Confirmed, rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want the record's 0 and 1 once revision 1 is prepared", c, k)
	}
}

// The pass that prepares a candidate and names it on the status asks for the next pass at
// once: that write is the pass's own, and the watch no longer delivers it.
func TestThePassThatNamesThePreparedCandidateAsksForTheNextAtOnce(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) }})
	p := reconcilerFor(t, f)
	for range 50 {
		res, err := p.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: p.key})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		rec, ok, err := f.roots.Lookup(context.Background(), releaseapply.Environment(f.release))
		if err != nil {
			t.Fatal(err)
		}
		if !ok || rec.Candidate != 1 {
			continue
		}
		if c, k := revisionsOnTheWire(t, p.key); c != 0 || k != 1 {
			t.Fatalf("status confirmedRevision %d candidateRevision %d after the pass that prepared revision 1, want 0 and 1", c, k)
		}
		if res.RequeueAfter != releaseapply.NextStep {
			t.Fatalf("the pass that named the prepared revision 1 asked for the next pass after %v, want %v", res.RequeueAfter, releaseapply.NextStep)
		}
		return
	}
	t.Fatal("no pass of 50 prepared revision 1")
}

// A status behind the record while an attempt of the pass before is still open waits for that
// attempt like any write of the namespace: Settle ends the step and asks for the pass after the
// wait, with no error the controller's backoff would stretch.
func TestRestatingTheRecordWaitsForAnOpenAttemptWithoutAnError(t *testing.T) {
	var f *effectsFixture
	f = effectsFor(t, faults{denyRoots: true, lose: func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots")
	}})
	if err := f.apply(t); err == nil {
		t.Fatal("the pass whose root CREATE lost its answer succeeded, want its error")
	}
	if p := f.pending(t); len(p) != 1 {
		t.Fatalf("pending %+v after the unanswered CREATE, want its attempt", p)
	}
	if rec := f.record(t); rec.Candidate != 1 {
		t.Fatalf("record candidate %d, want revision 1 prepared before the root CREATE", rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, f.key()); c != 0 || k != 0 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want none: the pass ended on the lost answer", c, k)
	}
	res, ended, err := f.applier.Settle(context.Background(), read(t, f.key()))
	if err != nil {
		t.Fatalf("settle on a status behind the record while an attempt is open: %v, want a wait", err)
	}
	if !ended || res.RequeueAfter != releaseapply.PendingRetry {
		t.Fatalf("settle while an attempt is open: ended %v, %+v; want the step ended and the next pass after %v", ended, res, releaseapply.PendingRetry)
	}
	if c, k := revisionsOnTheWire(t, f.key()); c != 0 || k != 0 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d written while an attempt is open, want none yet", c, k)
	}
}

// revisionOwners are the managers of the release's status that own confirmedRevision or
// candidateRevision.
func revisionOwners(t *testing.T, r *loopruntimev1.EnvironmentRelease) []string {
	t.Helper()
	var owners []string
	for _, e := range r.ManagedFields {
		if e.Subresource != "status" || e.FieldsV1 == nil {
			continue
		}
		var fields map[string]map[string]any
		if err := json.Unmarshal(e.FieldsV1.Raw, &fields); err != nil {
			t.Fatal(err)
		}
		_, confirmed := fields["f:status"]["f:confirmedRevision"]
		_, candidate := fields["f:status"]["f:candidateRevision"]
		if confirmed || candidate {
			owners = append(owners, e.Manager)
		}
	}
	return owners
}

// ownsStatusField reports whether manager owns field of the release's status.
func ownsStatusField(t *testing.T, r *loopruntimev1.EnvironmentRelease, manager, field string) bool {
	t.Helper()
	for _, e := range r.ManagedFields {
		if e.Subresource != "status" || e.FieldsV1 == nil || e.Manager != manager {
			continue
		}
		var fields map[string]map[string]any
		if err := json.Unmarshal(e.FieldsV1.Raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["f:status"]["f:"+field]; ok {
			return true
		}
	}
	return false
}

// writeRevisionAs writes one restated revision of the release's status as manager, with a
// merge patch: the field is that manager's from then on.
func writeRevisionAs(t *testing.T, key types.NamespacedName, manager, field string, value int64) {
	t.Helper()
	r := read(t, key)
	patch := client.MergeFrom(r.DeepCopy())
	switch field {
	case "confirmedRevision":
		r.Status.ConfirmedRevision = value
	case "candidateRevision":
		r.Status.CandidateRevision = value
	default:
		t.Fatalf("no restated revision %s", field)
	}
	if err := admin.Status().Patch(context.Background(), r, patch, client.FieldOwner(manager)); err != nil {
		t.Fatal(err)
	}
	if owners := revisionOwners(t, read(t, key)); !slices.Contains(owners, manager) {
		t.Fatalf("managers of the revisions %v, want %s among them", owners, manager)
	}
}

// dropManager removes manager's entries from the release's managed fields, as an
// administrator who undoes that manager's write does: the fields it owned are left to the
// others, or to none.
func dropManager(t *testing.T, key types.NamespacedName, manager string) {
	t.Helper()
	r := read(t, key)
	kept := r.ManagedFields[:0]
	for _, e := range r.ManagedFields {
		if e.Manager != manager {
			kept = append(kept, e)
		}
	}
	r.ManagedFields = kept
	if err := admin.Update(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if owners := revisionOwners(t, read(t, key)); slices.Contains(owners, manager) {
		t.Fatalf("managers of the revisions %v after dropping %s", owners, manager)
	}
}

// Another manager that writes one of the restated revisions owns a field only the operator
// may write: the operator cannot restate the record over it. The pass fails with a typed
// error, so the controller backs off instead of repeating it at once, and the release says on
// its RevisionFieldsOwned condition which manager owns which field. The revision the operator
// still owns alone stays as it is, and a pass that repeats writes nothing. Once that manager's
// fields are gone, the next pass restates the record and ends the condition.
func TestARevisionFieldAnotherManagerOwnsFailsThePassAndNamesIt(t *testing.T) {
	for _, tc := range []struct {
		name, field                  string
		values                       []int64
		keptConfirmed, keptCandidate int64
	}{
		{name: "candidateRevision", field: "candidateRevision", values: []int64{7}, keptConfirmed: 1, keptCandidate: 7},
		{name: "confirmedRevision", field: "confirmedRevision", values: []int64{5}, keptConfirmed: 5, keptCandidate: 0},
		// The other manager ends on the record's own value: once it is gone, the status already
		// restates the record, and only the condition is left to end.
		{name: "confirmedRevision at the record's value", field: "confirmedRevision", values: []int64{5, 1}, keptConfirmed: 1, keptCandidate: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) }})
			p := reconcilerFor(t, f)
			p.created()
			f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
			p.event()
			if c, k := revisionsOnTheWire(t, p.key); c != 1 || k != 0 {
				t.Fatalf("status confirmedRevision %d candidateRevision %d, want revision 1 confirmed", c, k)
			}
			for _, v := range tc.values {
				writeRevisionAs(t, p.key, "someone-else", tc.field, v)
			}
			before := len(f.sink.all())
			var afterFirst int
			for pass := 1; pass <= 2; pass++ {
				if pass == 2 {
					afterFirst = len(f.sink.all())
				}
				res, err := p.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: p.key})
				if !errors.Is(err, releaseapply.ErrRevisionFieldsOwned) {
					t.Fatalf("pass %d over %s someone-else owns: %+v, %v; want %v, for the controller's backoff", pass, tc.field, res, err, releaseapply.ErrRevisionFieldsOwned)
				}
				if res.RequeueAfter != 0 || res.Requeue {
					t.Fatalf("pass %d over %s someone-else owns asked for another pass (%+v), want the backoff of its error alone", pass, tc.field, res)
				}
			}
			got := read(t, p.key)
			owned := meta.FindStatusCondition(got.Status.Conditions, releaseapply.TypeRevisionFieldsOwned)
			if owned == nil || owned.Status != metav1.ConditionTrue || owned.Reason != releaseapply.ReasonForeignFieldManager ||
				!strings.Contains(owned.Message, "someone-else") || !strings.Contains(owned.Message, "status."+tc.field) {
				t.Fatalf("condition %s %+v, want True naming someone-else and status.%s", releaseapply.TypeRevisionFieldsOwned, owned, tc.field)
			}
			if c, k := revisionsOnTheWire(t, p.key); c != tc.keptConfirmed || k != tc.keptCandidate {
				t.Fatalf("status confirmedRevision %d candidateRevision %d after the refusal, want %d and %d: the operator's own revision kept, the other manager's left to it",
					c, k, tc.keptConfirmed, tc.keptCandidate)
			}
			if ownsStatusField(t, read(t, p.key), releaseapply.FieldManagerStatus, tc.field) {
				t.Fatalf("%s owns status.%s after the refusal, want it left to someone-else alone: the refusal sends no field another manager owns",
					releaseapply.FieldManagerStatus, tc.field)
			}
			for _, e := range f.inNamespace(before) {
				if e.Resource.Resource != "environmentreleases" {
					t.Fatalf("a pass over %s someone-else owns wrote %s %s %s", tc.field, e.Verb, e.Resource.Resource, e.Name)
				}
			}
			if again := f.inNamespace(afterFirst); len(again) != 0 {
				t.Fatalf("the second pass over %s someone-else owns wrote %+v, want nothing: the condition already says so", tc.field, again)
			}

			dropManager(t, p.key, "someone-else")
			p.event()
			got = read(t, p.key)
			if c := meta.FindStatusCondition(got.Status.Conditions, releaseapply.TypeRevisionFieldsOwned); c != nil {
				t.Fatalf("condition %+v once that manager's fields are gone, want it ended", c)
			}
			if c, k := revisionsOnTheWire(t, p.key); c != 1 || k != 0 {
				t.Fatalf("status confirmedRevision %d candidateRevision %d once that manager's fields are gone, want the record's 1 and none", c, k)
			}
		})
	}
}

// A release being deleted is not held for another manager's revision: its Deleting status goes
// out, and the operator does not restate the record over that manager's field.
func TestAReleaseBeingDeletedGoesOnPastAnotherManagersRevision(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) }})
	p := reconcilerFor(t, f)
	p.created()
	writeRevisionAs(t, p.key, "someone-else", "candidateRevision", 7)
	deleteRelease(t, p.key)
	p.event()
	if got := read(t, p.key); got.Status.Phase != loopruntimev1.ReleaseDeleting {
		t.Fatalf("phase %s of a release being deleted with a revision someone-else owns, want %s", got.Status.Phase, loopruntimev1.ReleaseDeleting)
	}
}

// deleteRelease deletes the release; its finalizer keeps it.
func deleteRelease(t *testing.T, key types.NamespacedName) {
	t.Helper()
	if err := admin.Delete(context.Background(), read(t, key)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, key); got.DeletionTimestamp == nil {
		t.Fatal("the release has no deletion timestamp after its DELETE")
	}
}

// A release being deleted keeps restating the record: the Deleting status is the last one a
// reader sees, and it names the revisions the record holds, not the ones from before the
// pass whose status write failed.
func TestAReleaseBeingDeletedRestatesTheRecord(t *testing.T) {
	var refuseStatus atomic.Bool
	f := effectsFor(t, faults{
		snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) },
		refuse: func(req *http.Request) error {
			if refuseStatus.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/environmentreleases/environment") {
				return errors.New("the release write was refused")
			}
			return nil
		},
	})
	p := reconcilerFor(t, f)
	p.created()
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	refuseStatus.Store(true)
	if err := p.once(); err == nil {
		t.Fatal("the pass that confirmed revision 1 wrote its status through a refused connection")
	}
	refuseStatus.Store(false)
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want revision 1 confirmed before its status write", rec.Confirmed, rec.Candidate)
	}
	deleteRelease(t, p.key)
	p.event()
	got := read(t, p.key)
	if got.Status.Phase != loopruntimev1.ReleaseDeleting {
		t.Fatalf("phase %s after the deletion, want %s", got.Status.Phase, loopruntimev1.ReleaseDeleting)
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 1 || k != 0 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d on the release being deleted, want the record's 1 and none", c, k)
	}
}

// A release being deleted confirms and gives up nothing: the outcome the agent recorded for
// its candidate does not move the record once the release is going away.
func TestAReleaseBeingDeletedSettlesNothing(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, strings.Repeat("a", 64)) }})
	p := reconcilerFor(t, f)
	p.created()
	deleteRelease(t, p.key)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	p.event()
	if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 1 {
		t.Fatalf("record confirmed %d candidate %d after the outcome of a release being deleted, want revision 1 still the candidate", rec.Confirmed, rec.Candidate)
	}
	if c, k := revisionsOnTheWire(t, p.key); c != 0 || k != 1 {
		t.Fatalf("status confirmedRevision %d candidateRevision %d, want the record's 0 and 1", c, k)
	}
}
