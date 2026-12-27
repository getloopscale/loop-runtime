// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The restore of a candidate that is given up (formal/delivery/ApplyDesign.tla Restore,
// RestoreDone and Abandon; #1609, #1498).
//
// A revision that changes only what the workload digest leaves out (the replicas, the
// Service, the PodDisruptionBudget, the ScaledObject) reuses the confirmed revision's root,
// and its pass writes those objects on the instance the confirmed revision runs. Giving the
// candidate up therefore takes two steps, in this order: the confirmed revision's objects of
// every root the two share are applied again, from the cell's own copy of the confirmed
// snapshot, and only then is the candidate dropped from the record. A candidate dropped first
// would leave its values on the confirmed instance, and nothing would ever restore them: the
// record no longer names the candidate whose effects they are.
//
// The copy is a ReleaseSnapshot, one of two slots per environment, written when the
// revision is prepared and before any object of it: then the release's spec is the
// revision's. The slot that holds the confirmed revision is never written.
//
// Until the barrier has a fenced DELETE of a root's dependent (#1710), a candidate that has,
// under a root it shares with the confirmed revision, an object the confirmed revision does
// not have there writes nothing under that root: the restore could not delete the object.
// Confirm writes the root's objects, that one included, from the candidate's own copy and
// before the record names it confirmed: the spec may already name a later revision, whose
// passes would never write them (ApplyDesign.tla ConfirmDeferred).

// ErrNoSnapshotCopy is a revision whose copy no slot holds: the cell could not restore it.
var ErrNoSnapshotCopy = errors.New("no slot holds the revision's snapshot")

// ErrConfirmRefused is a confirmation the cell refuses because an object of the revision on
// a root it shares with the confirmed revision cannot be written: another owner holds the
// object or one of its fields, or the API server refuses it as written. It wraps the cause
// (ErrNotOwned, barrier.ErrFieldOwned or the API server's refusal), and the release is
// Stalled with its reason. A new read does not change it: only a change in the namespace
// does. Any other error of Confirm is transient.
var ErrConfirmRefused = errors.New("the cell refuses the confirmation")

// ReasonConfirmRefused is the reason of the Stalled condition a refused confirmation records.
// It is not one of the effects' reasons: a pass of the spec still runs, and the next Confirm
// that goes through removes it.
const ReasonConfirmRefused = "ConfirmRefused"

// snapshotSlots reads the environment's two slots. A slot not created yet is nil. A slot of
// another environment is ErrNotOwned.
func (a *Applier) snapshotSlots(ctx context.Context, namespace, env string) ([]*loopruntimev1.ReleaseSnapshot, error) {
	out := make([]*loopruntimev1.ReleaseSnapshot, len(loopruntimev1.ReleaseSnapshotSlots))
	for i, name := range loopruntimev1.ReleaseSnapshotSlots {
		s := &loopruntimev1.ReleaseSnapshot{}
		err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, s)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read snapshot slot %s/%s: %w", namespace, name, err)
		}
		if s.Spec.EnvironmentUID != env {
			return nil, fmt.Errorf("%w: snapshot slot %s/%s is of environment %q", ErrNotOwned, namespace, name, s.Spec.EnvironmentUID)
		}
		out[i] = s
	}
	return out, nil
}

// parseStoredSnapshot reads a snapshot as a release or a slot holds it: in the encoding it
// travelled in, which the bytes name (cellapi.DecodeStoredSnapshot).
func parseStoredSnapshot(raw []byte) (celldelivery.Snapshot, error) {
	canonical, err := cellapi.DecodeStoredSnapshot(raw)
	if err != nil {
		return celldelivery.Snapshot{}, fmt.Errorf("%w: %w", celldelivery.ErrSnapshotInvalid, err)
	}
	return celldelivery.ParseSnapshot(canonical)
}

// snapshotCopy is the copy of revision's snapshot a slot holds.
func (a *Applier) snapshotCopy(ctx context.Context, namespace, env string, revision int64) ([]byte, error) {
	slots, err := a.snapshotSlots(ctx, namespace, env)
	if err != nil {
		return nil, err
	}
	for _, s := range slots {
		if s != nil && s.Spec.Revision == revision {
			return s.Spec.Snapshot, nil
		}
	}
	return nil, fmt.Errorf("%w: revision %d of %s", ErrNoSnapshotCopy, revision, env)
}

// keepSnapshot writes the snapshot of the release's revision, the record's candidate, to a
// slot that does not hold the confirmed revision, unless a slot holds it already. It runs
// after Prepare made the revision the candidate and before any object of it is written.
func (a *Applier) keepSnapshot(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, rec roots.Record) error {
	env, ns, revision := Environment(release), release.Namespace, release.Spec.Revision
	snapshot := release.Spec.Snapshot
	if len(snapshot) > cellapi.MaxSnapshotBytes {
		return fmt.Errorf("%w: a snapshot of %d bytes, at most %d", celldelivery.ErrSnapshotInvalid, len(snapshot), cellapi.MaxSnapshotBytes)
	}
	slots, err := a.snapshotSlots(ctx, ns, env)
	if err != nil {
		return err
	}
	target := -1
	for i, s := range slots {
		switch {
		case s != nil && s.Spec.Revision == revision:
			if !bytes.Equal(s.Spec.Snapshot, snapshot) {
				return fmt.Errorf("%w: snapshot slot %s holds another snapshot of revision %d", ErrNotOwned, s.Name, revision)
			}
			return nil
		case s != nil && rec.Confirmed != 0 && s.Spec.Revision == rec.Confirmed:
			// The confirmed revision's copy: what a restore reads.
		case target < 0 || (slots[target] != nil && (s == nil || s.Spec.Revision < slots[target].Spec.Revision)):
			target = i
		}
	}
	if target < 0 {
		return fmt.Errorf("releaseapply: both snapshot slots of %s hold the confirmed revision %d", env, rec.Confirmed)
	}
	want := &loopruntimev1.ReleaseSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.ReleaseSnapshotSlots[target], Namespace: ns, Labels: map[string]string{
			celldelivery.TenantIDLabel:       release.Spec.Identity.TenantID,
			celldelivery.ProjectIDLabel:      release.Spec.Identity.ProjectID,
			celldelivery.EnvironmentUIDLabel: env,
		}},
		Spec: loopruntimev1.ReleaseSnapshotSpec{EnvironmentUID: env, Revision: revision, Snapshot: snapshot},
	}
	if live := slots[target]; live != nil {
		want.UID, want.ResourceVersion = live.UID, live.ResourceVersion
		_, err = w.Update(ctx, want)
	} else {
		_, err = w.Create(ctx, want)
	}
	if rerr := a.resolve(ctx, env, err); rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("keep the snapshot of revision %d in slot %s: %w", revision, want.Name, err)
	}
	return nil
}

// Confirm records that the core confirmed the candidate revision. A slot must hold its
// snapshot: a confirmed revision the cell could not restore is never recorded. First its
// objects of every root it shares with the confirmed revision are written from that copy,
// the ones its passes deferred included, and only then does the record name it confirmed.
// A Confirm that ends between the two leaves the candidate on record with its objects
// written: a new Confirm writes them again, which changes nothing, and confirms. A Confirm
// of the revision the record confirms already, whatever revision is the candidate since,
// changes nothing. An object that cannot be written refuses the confirmation
// (ErrConfirmRefused) and records Stalled with ReasonConfirmRefused; the Confirm that goes
// through removes it. The caller queues the release once Confirm returns.
func (a *Applier) Confirm(ctx context.Context, release *loopruntimev1.EnvironmentRelease, revision int64) error {
	env := Environment(release)
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return err
	}
	if rec.Confirmed == revision {
		return a.endConfirmRefusal(ctx, release)
	}
	if rec.Candidate != revision {
		return fmt.Errorf("confirm revision %d: the candidate is %d", revision, rec.Candidate)
	}
	if _, err := a.snapshotCopy(ctx, release.Namespace, env, revision); err != nil {
		return fmt.Errorf("confirm revision %d: %w", revision, err)
	}
	if rec.Confirmed != 0 {
		end, err := a.writeShared(ctx, release, rec, revision)
		if err != nil {
			return fmt.Errorf("confirm revision %d: %w", revision, err)
		}
		if end.stall != "" {
			refused := fmt.Errorf("revision %d is not confirmed: %s: %w", revision, end.stall, end.cause)
			if _, err := a.stall(ctx, release, ReasonConfirmRefused, refused); err != nil {
				return fmt.Errorf("confirm revision %d: record the stall: %w", revision, err)
			}
			return fmt.Errorf("%w: %w", ErrConfirmRefused, refused)
		}
	}
	if err := a.Roots.Confirm(ctx, env, a.Generation, revision); err != nil {
		return err
	}
	return a.endConfirmRefusal(ctx, release)
}

// endConfirmRefusal removes the Stalled condition a refused confirmation recorded.
func (a *Applier) endConfirmRefusal(ctx context.Context, release *loopruntimev1.EnvironmentRelease) error {
	c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled)
	if c == nil || c.Reason != ReasonConfirmRefused {
		return nil
	}
	st := *release.Status.DeepCopy()
	meta.RemoveStatusCondition(&st.Conditions, loopruntimev1.TypeStalled)
	return a.RecordStatus(ctx, release, st)
}

// Abandon gives up the candidate revision: the confirmed revision's objects of every root
// the candidate shares with it are applied again, from the slot that holds the confirmed
// snapshot, and only once each of them is written is the candidate dropped from the record.
// Any failure leaves the candidate on record, so the next call restores again. The caller
// runs it in the release's own work queue: a pass that read the candidate and ran beside
// it could write the candidate's objects again after the restore.
func (a *Applier) Abandon(ctx context.Context, release *loopruntimev1.EnvironmentRelease, revision int64) error {
	env := Environment(release)
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return err
	}
	if rec.Candidate != revision {
		return fmt.Errorf("abandon revision %d: the candidate is %d", revision, rec.Candidate)
	}
	if rec.Confirmed != 0 {
		end, err := a.writeShared(ctx, release, rec, rec.Confirmed)
		if err == nil && end.stall != "" {
			err = fmt.Errorf("%s: %w", end.stall, end.cause)
		}
		if err != nil {
			return fmt.Errorf("abandon revision %d: restore revision %d: %w", revision, rec.Confirmed, err)
		}
		// The roots the two share reference again what the confirmed revision's content
		// refers to, and the record says so: nothing is retired before (roots.Store.Written).
		// The candidate wrote no root of the confirmed revision it does not share.
		if len(sharedRoots(rec)) > 0 {
			if err := a.restored(ctx, release, rec.Confirmed); err != nil {
				return fmt.Errorf("abandon revision %d: %w", revision, err)
			}
		}
	}
	return a.Roots.Abandon(ctx, env, a.Generation, revision)
}

// restored records that the confirmed revision's objects are back on every root of its own,
// from its copy: the restore wrote those it shares with the candidate, and the candidate's
// passes write no other root of it.
func (a *Applier) restored(ctx context.Context, release *loopruntimev1.EnvironmentRelease, confirmed int64) error {
	raw, err := a.snapshotCopy(ctx, release.Namespace, Environment(release), confirmed)
	if err != nil {
		return err
	}
	snap, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		return err
	}
	if err := a.Roots.Written(ctx, Environment(release), a.Generation, confirmed, rootComponentsOf(snap)); err != nil {
		return fmt.Errorf("record the restore of revision %d: %w", confirmed, err)
	}
	return nil
}

// writeShared applies, from the copy of revision, one of the record's candidate and
// confirmed revisions, its objects of the roots the two share: the restore of the confirmed
// revision, or the candidate's own objects before its confirmation. An object that does not
// go ends it with the stall a pass would take.
func (a *Applier) writeShared(ctx context.Context, release *loopruntimev1.EnvironmentRelease, rec roots.Record, revision int64) (passEnd, error) {
	env := Environment(release)
	if len(sharedRoots(rec)) == 0 {
		return passEnd{}, nil
	}
	w := a.writer(env)
	if open, err := w.ResolvePending(ctx); err != nil {
		return passEnd{}, err
	} else if len(open) > 0 {
		return passEnd{}, fmt.Errorf("%w: %d attempts of %s have no evidence of their end yet", barrier.ErrAttemptPending, len(open), env)
	}
	written, owners, scaled, err := a.sharedObjects(ctx, release, rec, revision)
	if err != nil {
		return passEnd{}, err
	}
	// The instance these roots run serves now: an object refused halfway would leave the root
	// part written, such as a Deployment at zero replicas without the ScaledObject that wakes
	// it. So nothing is written unless a dry run of every object goes. A conflict that shows
	// up between the dry run and the write still ends it halfway, and the next call writes
	// the root whole.
	if end, err := a.dryRunObjects(ctx, release, scaled, written, owners); err != nil || end.stall != "" {
		return end, err
	}
	end, _, err := a.applyObjects(ctx, w, release, scaled, written, owners)
	if err != nil {
		return passEnd{}, err
	}
	if end.requeue > 0 {
		return passEnd{}, fmt.Errorf("%w: a write of revision %d's shared roots waits for an attempt to end", barrier.ErrAttemptPending, revision)
	}
	return end, nil
}

// DeferredRefusal is why the objects the spec's revision, the record's candidate, would
// write on the roots it shares with the confirmed revision cannot be written now, by a dry
// run of each from the revision's own copy, or "" when they all go or there are none. The
// certification takes it (Certify): a revision the API activated is never given up, so its
// confirmation must not be refused for an object the cell could have seen it cannot write
// (ApplyDesign.tla GCertifyDeferred). It writes nothing.
func (a *Applier) DeferredRefusal(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (string, error) {
	revision := release.Spec.Revision
	rec, err := a.Roots.Get(ctx, Environment(release))
	if err != nil {
		return "", err
	}
	if rec.Candidate != revision || rec.Confirmed == 0 || len(sharedRoots(rec)) == 0 {
		return "", nil
	}
	objects, owners, scaled, err := a.sharedObjects(ctx, release, rec, revision)
	if err != nil {
		return "", fmt.Errorf("the objects revision %d writes on its shared roots: %w", revision, err)
	}
	end, err := a.dryRunObjects(ctx, release, scaled, objects, owners)
	if err != nil || end.stall == "" {
		return "", err
	}
	return fmt.Sprintf("%s: %v", end.stall, end.cause), nil
}

// sharedObjects are the objects of revision's copy on the roots the record's candidate and
// confirmed revisions share, placed and rewritten as applyObjects writes them, with the live
// root each hangs from.
func (a *Applier) sharedObjects(ctx context.Context, release *loopruntimev1.EnvironmentRelease, rec roots.Record, revision int64) ([]celldelivery.SnapshotObject, map[string]*loopruntimev1.OwnershipRoot, map[string]string, error) {
	env, ns := Environment(release), release.Namespace
	shared := sharedRoots(rec)
	raw, err := a.snapshotCopy(ctx, ns, env, revision)
	if err != nil {
		return nil, nil, nil, err
	}
	snap, err := parseStoredSnapshot(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	names := rec.Snapshots[revision]
	owners := map[string]*loopruntimev1.OwnershipRoot{}
	for _, r := range snap.Roots {
		if !shared[names[r.Name]] {
			continue
		}
		root, err := a.liveRoot(ctx, ns, rec, names[r.Name])
		if err != nil {
			return nil, nil, nil, err
		}
		owners[r.Name] = root
	}
	placement, _, err := a.placement(ctx, env, ns, snap, names)
	if err != nil {
		return nil, nil, nil, err
	}
	objects, err := celldelivery.Rewrite(snap, placement)
	if err != nil {
		return nil, nil, nil, err
	}
	var written []celldelivery.SnapshotObject
	for _, o := range objects {
		if shared[names[o.Root]] {
			written = append(written, o)
		}
	}
	// The Deployment each ScaledObject scales, by the instance names of the cell.
	scaled := celldelivery.Snapshot{Roots: snap.Roots, Objects: objects}.ScaledDeployments()
	return workloadsFirst(snap, written), owners, scaled, nil
}

// dryRunObjects is what applyObjects would end with, short of a wait, by a server-side dry
// run of each object under the stable manager: an object another owner holds, a field another
// manager owns, or an object the API server refuses as written is the stall the write would
// take. It stores nothing.
func (a *Applier) dryRunObjects(ctx context.Context, release *loopruntimev1.EnvironmentRelease, scaled map[string]string, objects []celldelivery.SnapshotObject, owners map[string]*loopruntimev1.OwnershipRoot) (passEnd, error) {
	ns := release.Namespace
	for _, o := range objects {
		doc, err := json.Marshal(o.Manifest)
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		}
		obj, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: ns, Identity: release.Spec.Identity})
		if err == nil {
			err = celldelivery.OwnedBy(obj, owners[o.Root])
		}
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		}
		if err := a.leaveReplicas(ctx, obj, o.Root, scaled); err != nil {
			return passEnd{}, err
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		err = a.Reader.Get(ctx, client.ObjectKeyFromObject(obj), live)
		switch {
		case err == nil:
			if err := ownedByRoot(live, owners[o.Root]); err != nil {
				return passEnd{stall: ReasonObjectNotOwned, cause: err}, nil
			}
		case !apierrors.IsNotFound(err):
			return passEnd{}, fmt.Errorf("read %s %s/%s for its dry run: %w", obj.GetKind(), ns, obj.GetName(), err)
		}
		dry := obj.DeepCopy()
		dry.SetManagedFields(nil)
		err = a.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry), client.FieldOwner(FieldManagerObjects), client.DryRunAll)
		switch {
		case err == nil:
		case fieldManagerConflict(err):
			return passEnd{stall: ReasonFieldOwned, cause: fmt.Errorf("%w: dry run of %s %s/%s: %v", barrier.ErrFieldOwned, obj.GetKind(), ns, obj.GetName(), err)}, nil
		case apierrors.IsInvalid(err):
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		default:
			return passEnd{}, fmt.Errorf("dry run of %s %s/%s: %w", obj.GetKind(), ns, obj.GetName(), err)
		}
	}
	return passEnd{}, nil
}

// fieldManagerConflict reports whether err is a 409 that names a field another manager owns.
func fieldManagerConflict(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsConflict(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, c := range status.Status().Details.Causes {
		if c.Type == metav1.CauseTypeFieldManagerConflict {
			return true
		}
	}
	return false
}

// sharedRoots are the roots the record's candidate and confirmed revisions both run under.
func sharedRoots(rec roots.Record) map[string]bool {
	confirmed := map[string]bool{}
	for _, name := range rec.Snapshots[rec.Confirmed] {
		confirmed[name] = true
	}
	shared := map[string]bool{}
	for _, name := range rec.Snapshots[rec.Candidate] {
		if confirmed[name] {
			shared[name] = true
		}
	}
	return shared
}

// liveRoot is the OwnershipRoot the record holds under name, read with the UID on record.
func (a *Applier) liveRoot(ctx context.Context, namespace string, rec roots.Record, name string) (*loopruntimev1.OwnershipRoot, error) {
	held, ok := rec.Roots[name]
	if !ok || held.UID == "" {
		return nil, fmt.Errorf("releaseapply: the record holds no ready root %s", name)
	}
	live := &loopruntimev1.OwnershipRoot{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, live); err != nil {
		return nil, fmt.Errorf("read root %s: %w", name, err)
	}
	if live.UID != held.UID {
		return nil, fmt.Errorf("%w: root %s has UID %s, the record holds %s", ErrNotOwned, name, live.UID, held.UID)
	}
	return live, nil
}

// deferredOnSharedRoots drops, from a candidate's objects, every one under a root it shares
// with the confirmed revision where the candidate has an object the confirmed revision does
// not have: the restore could not remove that object (#1710). Confirm applies them all.
func (a *Applier) deferredOnSharedRoots(ctx context.Context, release *loopruntimev1.EnvironmentRelease, names map[string]string, objects []celldelivery.SnapshotObject) ([]celldelivery.SnapshotObject, []celldelivery.SnapshotObject, error) {
	env := Environment(release)
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	if rec.Confirmed == 0 || rec.Confirmed == release.Spec.Revision {
		return objects, nil, nil
	}
	shared := sharedRoots(rec)
	if len(shared) == 0 {
		return objects, nil, nil
	}
	raw, err := a.snapshotCopy(ctx, release.Namespace, env, rec.Confirmed)
	if err != nil {
		return nil, nil, err
	}
	snap, err := parseStoredSnapshot(raw)
	if err != nil {
		return nil, nil, err
	}
	confirmedNames := rec.Snapshots[rec.Confirmed]
	placement, _, err := a.placement(ctx, env, release.Namespace, snap, confirmedNames)
	if err != nil {
		return nil, nil, err
	}
	confirmed, err := celldelivery.Rewrite(snap, placement)
	if err != nil {
		return nil, nil, err
	}
	held := map[string]bool{}
	for _, o := range confirmed {
		if shared[confirmedNames[o.Root]] {
			held[objectID(confirmedNames[o.Root], o.Manifest)] = true
		}
	}
	// A root with any such object is left as the confirmed revision wrote it: the rest of the
	// candidate's objects there may depend on the one held back, such as a Deployment at zero
	// replicas on the ScaledObject that wakes it, and would run the confirmed instance without it.
	deferred := map[string]bool{}
	for _, o := range objects {
		if root := names[o.Root]; shared[root] && !held[objectID(root, o.Manifest)] {
			deferred[root] = true
		}
	}
	out := objects[:0:0]
	for _, o := range objects {
		if !deferred[names[o.Root]] {
			out = append(out, o)
		}
	}
	// What runs on a deferred root is the confirmed revision's objects there, under the
	// candidate's own name of that root: the health of the candidate's component reads them.
	candidateRoot := map[string]string{}
	for name, root := range names {
		candidateRoot[root] = name
	}
	var running []celldelivery.SnapshotObject
	for _, o := range confirmed {
		if root := confirmedNames[o.Root]; deferred[root] {
			o.Root = candidateRoot[root]
			running = append(running, o)
		}
	}
	return out, running, nil
}

// objectID names an object of a root by the root, its group, kind and name.
func objectID(root string, manifest map[string]any) string {
	apiVersion, _ := manifest["apiVersion"].(string)
	kind, _ := manifest["kind"].(string)
	meta, _ := manifest["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	group := apiVersion
	if i := bytes.IndexByte([]byte(apiVersion), '/'); i >= 0 {
		group = apiVersion[:i]
	} else {
		group = ""
	}
	return root + "|" + group + "|" + kind + "|" + name
}
