// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// reroutedSnapshot is servedSnapshot with routes whose content is digest too: each revision of
// another image runs a routes root of its own, whose IngressRoute has the host and priority of
// the one it replaces.
func reroutedSnapshot(t *testing.T, namespace, digest string) []byte {
	t.Helper()
	s, err := celldelivery.ParseSnapshot(servedSnapshot(t, namespace, digest))
	if err != nil {
		t.Fatal(err)
	}
	for i := range s.Roots {
		if s.Roots[i].Unit == loopruntimev1.OwnershipUnitRoutes {
			s.Roots[i].Content = digest
		}
	}
	b, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The images of the two revisions.
var digestA, digestB = strings.Repeat("a", 64), strings.Repeat("b", 64)

var ingressRoutes = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"}

// ingressRoutesOf returns the IngressRoutes of the namespace that root controls.
func ingressRoutesOf(t *testing.T, namespace, root string) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(ingressRoutes)
	if err := admin.List(context.Background(), list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	var out []unstructured.Unstructured
	for _, r := range list.Items {
		for _, ref := range r.GetOwnerReferences() {
			if ref.Controller != nil && *ref.Controller && ref.Name == root {
				out = append(out, r)
			}
		}
	}
	return out
}

// strandedRoutes is a RouteProbe of routers that hold the replaced routes root's IngressRoute
// and the confirmed one's, with the same host and priority, and serve the replaced one, as
// Traefik did in kind (TestEveryRouterServesTheNewRoutesRootOnceItsRevisionIsConfirmed): no
// router serves the confirmed revision while that IngressRoute is there.
type strandedRoutes struct {
	t        *testing.T
	replaced string
}

func (s strandedRoutes) Serves(_ context.Context, route routes.Served) error {
	if held := ingressRoutesOf(s.t, route.Namespace, s.replaced); len(held) > 0 {
		return fmt.Errorf("%w: the routers serve IngressRoute %s of %s", routes.ErrNotConverged, held[0].GetName(), s.replaced)
	}
	return nil
}

// collect does what the garbage collector does once a root is deleted in the foreground: it
// deletes the root's IngressRoutes and lets the root go.
func collect(t *testing.T, namespace, root string) {
	t.Helper()
	ctx := context.Background()
	for _, r := range ingressRoutesOf(t, namespace, root) {
		if err := admin.Delete(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	live := &loopruntimev1.OwnershipRoot{}
	if err := admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: root}, live); err != nil {
		t.Fatal(err)
	}
	patch := client.MergeFrom(live.DeepCopy())
	live.SetFinalizers(nil)
	if err := admin.Patch(ctx, live, patch); err != nil {
		t.Fatal(err)
	}
}

// ApplyDesign.tla, DeleteStaleRoute with GStaleRouteFirst: revision 2 changes the image and the
// routes, so it runs a routes root of its own beside revision 1's. Once revision 2 is
// confirmed, revision 1's routes root goes first, with no probe: the routers serve its
// IngressRoute while it is there, so the probe could never see revision 2 served. Revision 1's
// instance is decided only once that IngressRoute is gone and the routers serve revision 2.
// With the probe in front of the routes root, nothing is ever retired.
func TestAReplacedRoutesRootGoesBeforeTheInstanceItLeadsTo(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return reroutedSnapshot(t, ns, digestA) }})
	f.applier.RouteConvergence = strandedRoutes{t: t, replaced: "web-routes-r1"}
	key := confirmedTwice(t, f, func(ns, digest string) []byte { return reroutedSnapshot(t, ns, digest) })
	ctx, ns := context.Background(), f.release.Namespace
	for _, root := range []string{"web-routes-r1", "web-routes-r2"} {
		if len(ingressRoutesOf(t, ns, root)) == 0 {
			t.Fatalf("%s has no IngressRoute: the test proves nothing", root)
		}
	}
	pass := func(what string) {
		t.Helper()
		if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	pass("the first pass of the confirmed revision 2")
	if st := f.rootRecord(t, "web-routes-r1").State; st != roots.StateRetiring {
		t.Fatalf("revision 1's routes root is %s after the first pass of revision 2, want Retiring before any probe", st)
	}
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s while its routes root's IngressRoute is there", st)
	}
	pass("the pass that deletes revision 1's routes root")
	if st := f.rootRecord(t, "web-routes-r1").State; st != roots.StateTerminating {
		t.Fatalf("revision 1's routes root is %s, want Terminating before the instance is decided", st)
	}
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s while its routes root's IngressRoute is there", st)
	}
	collect(t, ns, "web-routes-r1")
	for i := 0; i < 4 && f.rootRecord(t, "web-workload-r1").State == roots.StateRetained; i++ {
		pass("a pass once revision 1's IngressRoute is gone")
	}
	if st := f.rootRecord(t, "web-workload-r1").State; st == roots.StateRetained {
		t.Fatalf("revision 1's workload root is still %s once the routers serve revision 2", st)
	}
	routeConverged(t, read(t, key), "True", releaseapply.ReasonRouteConverged)
}

// A candidate the API ended is given up and the confirmed revision's content restored, while
// the spec still names the candidate's revision, so no pass of the confirmed revision runs.
// The roots the candidate made are retired all the same, from the confirmed revision's copy,
// once the routers serve its routes.
// The release and its slots keep the snapshot in the encoding it travelled in, so the
// confirmed copy the retirement reads may be gzip.
func TestTheRootsOfAGivenUpCandidateAreRetiredWhileItsRevisionHasEnded(t *testing.T) {
	encodings := map[string]func([]byte) []byte{
		"json": func(raw []byte) []byte { return raw },
		"gzip": func(raw []byte) []byte {
			out, err := cellapi.EncodeSnapshotGzip(raw)
			if err != nil {
				t.Fatal(err)
			}
			return out
		},
	}
	for name, encode := range encodings {
		t.Run(name, func(t *testing.T) { givenUpRootsAreRetired(t, encode) })
	}
}

func givenUpRootsAreRetired(t *testing.T, encode func([]byte) []byte) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return encode(servedSnapshot(t, ns, digestA)) }})
	probe := &heldRoutes{serves: 1}
	f.applier.RouteConvergence = probe
	f.applyRead(t)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	f.settle(t)
	f.deliver(t, 2, encode(servedSnapshot(t, f.release.Namespace, digestB)))
	f.applyRead(t)
	if st := f.rootRecord(t, "web-workload-r2").State; st != roots.StateRetained {
		t.Fatalf("revision 2's workload root is %s after its pass", st)
	}
	f.recordOutcome(t, loopruntimev1.CandidateFailed)
	f.settle(t)
	if rec := f.record(t); rec.Candidate != 0 || rec.Confirmed != 1 {
		t.Fatalf("record candidate %d confirmed %d, want revision 2 given up", rec.Candidate, rec.Confirmed)
	}
	// The reconciler queues the release again only on what its result asks for: a status
	// write raises no event (ReleaseChanged). Each pass while revision 2's roots remain
	// asks for the next one, or nothing would retire them.
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	pass := func(what string) {
		t.Helper()
		res, err := f.applier.Apply(context.Background(), f.admitted(t, key))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if st := f.rootRecord(t, "web-workload-r2").State; st == roots.StateRetained && res.RequeueAfter <= 0 {
			t.Fatalf("%s leaves revision 2's workload root %s and asks for no next pass (%+v)", what, st, res)
		}
	}
	pass("the pass that stalls the ended revision 2")
	stalledWith(t, f, releaseapply.ReasonRevisionEnded)
	for i := 0; i < 4 && f.rootRecord(t, "web-workload-r2").State == roots.StateRetained; i++ {
		pass("a pass of the ended revision 2")
	}
	if st := f.rootRecord(t, "web-workload-r2").State; st == roots.StateRetained {
		t.Fatalf("the workload root of the given up revision 2 is still %s while the spec names it", st)
	}
	for _, q := range probe.questions() {
		if q.Revision != 1 {
			t.Fatalf("the probe was asked about revision %d, want the confirmed revision 1", q.Revision)
		}
	}
}

// A candidate stalled by its own effects (an object the API server refuses) and given up on
// the failure the API records leaves the roots it prepared to no revision: the passes after
// it retire them from the confirmed revision's copy, as for a revision whose operation ended,
// and each pass while they remain asks for the next one.
func TestTheRootsOfACandidateStalledByItsEffectsAreRetiredOnceItIsGivenUp(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, digestA) }})
	probe := &heldRoutes{serves: 1}
	f.applier.RouteConvergence = probe
	f.applyRead(t)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	f.settle(t)
	s, err := celldelivery.ParseSnapshot(servedSnapshot(t, f.release.Namespace, digestB))
	if err != nil {
		t.Fatal(err)
	}
	s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
		"metadata": map[string]any{"name": "web-invalid", "namespace": f.release.Namespace},
		"spec":     map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"not a key!": "1"}}},
	}})
	key := func(o celldelivery.SnapshotObject) string {
		return strings.Join([]string{o.Root, o.Manifest["apiVersion"].(string), o.Manifest["kind"].(string),
			o.Manifest["metadata"].(map[string]any)["name"].(string)}, "\x00")
	}
	slices.SortFunc(s.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	invalid, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	f.deliver(t, 2, invalid)
	release := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	for i := 0; i < 4 && stalledReason(t, release) == ""; i++ {
		if _, err := f.applier.Apply(context.Background(), f.admitted(t, release)); err != nil {
			t.Fatal(err)
		}
	}
	stalledWith(t, f, releaseapply.ReasonObjectInvalid)
	if st := f.rootRecord(t, "web-workload-r2").State; st != roots.StateRetained {
		t.Fatalf("revision 2's workload root is %s after the pass that stalled it, want it prepared and Retained", st)
	}
	f.recordOutcome(t, loopruntimev1.CandidateFailed)
	f.settle(t)
	if rec := f.record(t); rec.Candidate != 0 || rec.Confirmed != 1 {
		t.Fatalf("record candidate %d confirmed %d, want revision 2 given up", rec.Candidate, rec.Confirmed)
	}
	for i := 0; i < 4 && f.rootRecord(t, "web-workload-r2").State == roots.StateRetained; i++ {
		res, err := f.applier.Apply(context.Background(), f.admitted(t, release))
		if err != nil {
			t.Fatal(err)
		}
		if st := f.rootRecord(t, "web-workload-r2").State; st == roots.StateRetained && res.RequeueAfter <= 0 {
			t.Fatalf("a pass of the given up revision 2 leaves its workload root %s and asks for no next pass (%+v)", st, res)
		}
	}
	if st := f.rootRecord(t, "web-workload-r2").State; st == roots.StateRetained {
		t.Fatalf("the workload root of the given up revision 2 is still %s", st)
	}
}

// stalledReason is the reason of the release's Stalled condition on its current generation,
// or "" when it is not stalled.
func stalledReason(t *testing.T, key types.NamespacedName) string {
	t.Helper()
	r := read(t, key)
	c := meta.FindStatusCondition(r.Status.Conditions, loopruntimev1.TypeStalled)
	if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != r.Generation {
		return ""
	}
	return c.Reason
}
