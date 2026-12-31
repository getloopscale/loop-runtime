// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// A pass of the effects decides on one read of the release, and a newer revision can be
// delivered before its first write. The pass's first decision on a revision not yet confirmed is
// roots.Prepare, a conditional update of the environment's record that does not look at the
// release. While the record is free for the read's revision, the late effects take it as the
// candidate and hang only from its roots, beside the copy of its snapshot in a slot that is
// not the confirmed revision's, and the newer revision waits until that candidate is dropped. Once the record moved past the read's revision, the pass writes no root and no
// object; it may still open the record and end attempts an earlier pass left open.
//
// Not covered here: a late pass of the confirmed revision applies its objects again
// (rootsOf), and a late pass of the record's candidate goes on with its snapshot; a candidate
// that reuses a confirmed root, and its restore by Applier.Abandon, are the tests of
// shared_root_scale_test.go. The release lifecycle does not call Applier.Abandon yet: the
// tests take the record's step with roots.Abandon.

// rootGVR is the resource of the roots.
var rootGVR = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}

// nextRevisionContent is the content of root web in the revision after the fixture's: another
// content, so the next revision never reuses web-r1.
var nextRevisionContent = strings.Repeat("b", 64)

// nextSnapshot is the fixture's next revision: root web with nextRevisionContent and the
// PodDisruptionBudget web-config-2 hanging from it, an object of its own name.
func nextSnapshot(t *testing.T, namespace string) []byte {
	t.Helper()
	return snapshotWith(t, namespace, nextRevisionContent, "web-config-2")
}

// snapshotWith is a snapshot of root web with content, and the PodDisruptionBudget object hanging
// from it. A kind the renderer emits: the cell refuses a snapshot of any other.
func snapshotWith(t *testing.T, namespace, content, object string) []byte {
	t.Helper()
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent,
			Content: content, RefersTo: []string{}}},
		Objects: []celldelivery.SnapshotObject{{Root: "web", Manifest: map[string]any{
			"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": map[string]any{"name": object, "namespace": namespace},
			"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"a": "2"}}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the next revision's snapshot: %v", err)
	}
	return b
}

// deliverNext writes the release's next revision as the agent does: a new spec, revision 2.
func (f *effectsFixture) deliverNext(t *testing.T) {
	t.Helper()
	f.deliver(t, f.release.Spec.Revision+1, nextSnapshot(t, f.release.Namespace))
}

// deliver writes revision with snapshot on the release, as the agent does.
func (f *effectsFixture) deliver(t *testing.T, revision int64, snapshot []byte) {
	t.Helper()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	r := read(t, key)
	r.Spec.Revision = revision
	r.Spec.Snapshot = snapshot
	if err := admin.Update(context.Background(), r); err != nil {
		t.Fatalf("deliver revision %d: %v", r.Spec.Revision, err)
	}
}

// inNamespace is the effects of the pass in the environment's namespace, after the first
// before of them: the roots and objects it wrote, not the record, nor the namespace's hold,
// which belongs to no revision and which every pass takes before its first write.
func (f *effectsFixture) inNamespace(before int) []releaseapply.Effect {
	var out []releaseapply.Effect
	for _, e := range f.sink.all()[before:] {
		if e.Resource.Resource == "rolebindings" && e.Name == barrier.HoldName {
			continue
		}
		// The platform Services are the namespace's, as the hold is: the same for every
		// revision of the environment, written once, and never a revision's late effect.
		if e.Resource.Resource == "services" && celldelivery.PlatformService(e.Name) {
			continue
		}
		if e.Namespace == f.release.Namespace {
			out = append(out, e)
		}
	}
	return out
}

func (f *effectsFixture) record(t *testing.T) roots.Record {
	t.Helper()
	r, err := f.roots.Get(context.Background(), releaseapply.Environment(f.release))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A newer revision delivered between the pass's read and its first write, before the record
// takes the read's revision or right before the first CREATE of a root: the record is free
// for the read's revision, so the pass takes it as the candidate, and each of its effects is
// one of that revision, hanging from that revision's root. Its status write on the
// superseded read is refused. The pass of the newer revision writes nothing while the
// superseded one is the candidate. Once the record drops that candidate (roots.Abandon, the
// record's step a compensation ends with, which the release lifecycle does not take yet), the
// pass of the newer revision goes on under roots of its own, and the superseded revision's
// root is no longer protected.
func TestALateEffectHangsFromTheSupersededRevisionUntilItIsCompensated(t *testing.T) {
	for name, beforeTheRecord := range map[string]bool{"before the record takes the read's revision": true, "before the first CREATE of a root": false} {
		t.Run(name, func(t *testing.T) {
			var f *effectsFixture
			var delivered atomic.Bool
			f = effectsFor(t, faults{refuse: func(req *http.Request) error {
				// The pass's first update of the record, which comes before or is the update
				// of roots.Prepare, or its first write in the environment's namespace.
				first := f.isRecordWrite(req) && req.Method != http.MethodPost
				if !beforeTheRecord {
					first = req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots")
				}
				if first && delivered.CompareAndSwap(false, true) {
					f.deliverNext(t)
				}
				return nil
			}})
			ctx, env := context.Background(), releaseapply.Environment(f.release)
			key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
			stale := read(t, key)
			// The pass's status write follows the read, which revision 2 superseded: it is
			// refused, and the pass asks for the next one, which reads the release again, at once.
			if res, err := f.applier.Apply(ctx, stale); err != nil || res.RequeueAfter != releaseapply.NextStep {
				t.Fatalf("the pass on the read of revision 1: %+v, %v; want it to end and ask for the next pass at once", res, err)
			}
			if !delivered.Load() {
				t.Fatal("revision 2 was never delivered: the pass never reached the write the delivery waits for")
			}
			if got := read(t, key).Spec.Revision; got != 2 {
				t.Fatalf("the release names revision %d after the pass, want 2", got)
			}
			late := f.inNamespace(0)
			if len(late) == 0 {
				t.Fatal("the pass wrote nothing in the environment's namespace")
			}
			copies := 0
			for _, e := range late {
				// The copy of the revision's snapshot hangs from no root: it outlives the
				// abandon of the revision's roots, so its own checks follow the loop.
				if e.Resource.Resource == "releasesnapshots" {
					if e.Revision != 1 {
						t.Fatalf("the late pass wrote the copy %s of revision %d, want revision 1", e.Name, e.Revision)
					}
					copies++
					continue
				}
				if e.Revision != 1 || e.Root != "web-r1" {
					t.Fatalf("a late effect of the read of revision 1 is %s %s of revision %d from root %q, want revision 1 from web-r1", e.Verb, e.Name, e.Revision, e.Root)
				}
			}
			rec := f.record(t)
			if rec.Candidate != 1 {
				t.Fatalf("the record's candidate is %d after the late pass, want 1", rec.Candidate)
			}
			if got := f.slots(t); copies == 0 || string(got[1]) != string(stale.Spec.Snapshot) || (rec.Confirmed != 0 && got[rec.Confirmed] == nil) {
				t.Fatalf("after %d writes of a copy the slots hold revisions %v, want revision 1's own snapshot beside the confirmed revision %d's", copies, keys(got), rec.Confirmed)
			}
			st := *stale.Status.DeepCopy()
			st.ObservedGeneration = stale.Generation
			if err := f.applier.RecordStatus(ctx, stale, st); !errors.Is(err, barrier.ErrApplyConflict) {
				t.Fatalf("a status write on the superseded read: %v, want %v", err, barrier.ErrApplyConflict)
			}

			before := len(f.sink.all())
			fresh := read(t, key)
			if _, err := f.applier.Apply(ctx, fresh); !errors.Is(err, roots.ErrPreparing) {
				t.Fatalf("the pass of revision 2 while revision 1 is the candidate: %v, want %v", err, roots.ErrPreparing)
			}
			if e := f.inNamespace(before); len(e) != 0 {
				t.Fatalf("the pass of revision 2 wrote while revision 1 is the candidate: %+v", e)
			}

			if err := f.roots.Abandon(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("abandon revision 1: %v", err)
			}
			if _, err := f.applier.Apply(ctx, fresh); err != nil {
				t.Fatalf("the pass of revision 2 once revision 1 is abandoned: %v", err)
			}
			rec = f.record(t)
			if rec.Candidate != 2 || rec.Snapshots[2]["web"] != "web-r2" {
				t.Fatalf("record candidate %d with snapshot %v, want revision 2 under web-r2", rec.Candidate, rec.Snapshots[2])
			}
			if rec.Protected()["web-r1"] {
				t.Fatal("web-r1 of the abandoned revision is still protected")
			}
			pdb := &policyv1.PodDisruptionBudget{}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: f.release.Namespace, Name: "web-config-2"}, pdb); err != nil {
				t.Fatalf("revision 2's object: %v", err)
			}
			if c := f.controllerOf(t); c == nil || c.UID != f.rootRecord(t, "web-r1").UID {
				t.Fatalf("web-config of revision 1 is controlled by %+v, want web-r1 still: revision 2 does not write over it", c)
			}
		})
	}
}

// Once the record moved past the read's revision, the pass on that read writes nothing in the
// environment's namespace: not while another revision is the candidate, nor once a later
// revision is confirmed, nor once the read's own revision was prepared and abandoned, even
// when it reuses the confirmed revision's root and so takes no root name of its own.
func TestALateEffectIsRefusedOnceTheRecordMovedPastItsRead(t *testing.T) {
	ctx := context.Background()
	prepare := func(t *testing.T, f *effectsFixture, revision int64, content string) map[string]string {
		t.Helper()
		snapshot, _, err := f.roots.Prepare(ctx, releaseapply.Environment(f.release), f.applier.Generation, revision,
			[]roots.Component{{Name: "web", Content: content, GVR: rootGVR}})
		if err != nil {
			t.Fatalf("prepare revision %d: %v", revision, err)
		}
		return snapshot
	}
	for name, tc := range map[string]struct {
		// moved takes the record past the read, and returns the read the pass goes on with.
		moved func(t *testing.T, f *effectsFixture) *loopruntimev1.EnvironmentRelease
		want  error
	}{
		"a later revision is the candidate": {want: roots.ErrPreparing, moved: func(t *testing.T, f *effectsFixture) *loopruntimev1.EnvironmentRelease {
			stale := read(t, f.key())
			f.deliverNext(t)
			f.open(t)
			prepare(t, f, 2, nextRevisionContent)
			return stale
		}},
		"a later revision is confirmed": {want: roots.ErrPreparedBefore, moved: func(t *testing.T, f *effectsFixture) *loopruntimev1.EnvironmentRelease {
			stale := read(t, f.key())
			f.deliverNext(t)
			f.open(t)
			env := releaseapply.Environment(f.release)
			if err := f.roots.Ready(ctx, env, prepare(t, f, 2, nextRevisionContent)["web"], types.UID(randomUID(t))); err != nil {
				t.Fatal(err)
			}
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 2); err != nil {
				t.Fatalf("confirm revision 2: %v", err)
			}
			return stale
		}},
		"the read's revision was abandoned, through the confirmed revision's root": {want: roots.ErrPreparedBefore, moved: func(t *testing.T, f *effectsFixture) *loopruntimev1.EnvironmentRelease {
			env := releaseapply.Environment(f.release)
			if err := f.apply(t); err != nil {
				t.Fatalf("the pass of revision 1: %v", err)
			}
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("confirm revision 1: %v", err)
			}
			// Revision 2 has revision 1's content: it reuses web-r1 and takes no root of its own.
			f.deliver(t, 2, webSnapshot(t, f.release.Namespace))
			stale := read(t, f.key())
			if got := prepare(t, f, 2, strings.Repeat("a", 64))["web"]; got != "web-r1" {
				t.Fatalf("revision 2 takes root %s, want web-r1 reused", got)
			}
			if err := f.roots.Abandon(ctx, env, f.applier.Generation, 2); err != nil {
				t.Fatalf("abandon revision 2: %v", err)
			}
			f.deliver(t, 3, snapshotWith(t, f.release.Namespace, nextRevisionContent, "web-config-3"))
			return stale
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := effectsFor(t, faults{})
			stale := tc.moved(t, f)
			was := f.record(t)
			before := len(f.sink.all())
			if _, err := f.applier.Apply(ctx, stale); !errors.Is(err, tc.want) {
				t.Fatalf("the pass on the read of revision %d: %v, want %v", stale.Spec.Revision, err, tc.want)
			}
			if e := f.inNamespace(before); len(e) != 0 {
				t.Fatalf("the pass on the superseded read wrote: %+v", e)
			}
			if rec := f.record(t); !reflect.DeepEqual(rec, was) {
				t.Fatalf("the pass on the superseded read changed the roots' record from %+v to %+v", was, rec)
			}
		})
	}
}

func (f *effectsFixture) key() types.NamespacedName {
	return types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
}

// open opens the environment's record as a pass does before roots.Prepare.
func (f *effectsFixture) open(t *testing.T) {
	t.Helper()
	ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
	if err := f.writes.Open(ctx, env, f.applier.Generation, ns); err != nil {
		t.Fatal(err)
	}
	if err := f.roots.Open(ctx, env, ns); err != nil {
		t.Fatal(err)
	}
}
