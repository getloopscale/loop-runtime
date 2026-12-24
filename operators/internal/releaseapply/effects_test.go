// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// effectsPlatform is the namespace of the barrier's records in these tests.
const effectsPlatform = "loop-runtime-system"

// webSnapshot is a snapshot of one component root, web, and one ConfigMap of namespace hanging
// from it, in
// the canonical encoding the cell reads.
func webSnapshot(t *testing.T, namespace string) []byte {
	t.Helper()
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent,
			Content: strings.Repeat("a", 64), RefersTo: []string{}}},
		Objects: []celldelivery.SnapshotObject{{Root: "web", Manifest: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "web-config", "namespace": namespace}, "data": map[string]any{"a": "1"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// faultFunc decides, for each request the operator sends, whether its answer is lost: the
// request reaches the API server and the operator sees an error instead of the answer.
type faultFunc func(req *http.Request) bool

// effectsFixture is an Applier for a release, the operator's effects, and the records.
type effectsFixture struct {
	applier *releaseapply.Applier
	sink    *effectSink
	release *loopruntimev1.EnvironmentRelease
	writes  *barrier.Store
	roots   *roots.Store
}

// platformOnce creates the records' namespace once.
var platformOnce atomic.Bool

func effectsFor(t *testing.T, user string, lose faultFunc) *effectsFixture {
	t.Helper()
	cluster(t)
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "effects-"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	// An environment of its own: the barrier's record is the environment's.
	release := &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "environment", Namespace: ns.Name},
		Spec: loopruntimev1.EnvironmentReleaseSpec{
			Identity: loopruntimev1.EnvironmentIdentity{
				TenantUID: "11111111-1111-1111-1111-111111111111", ProjectUID: "22222222-2222-2222-2222-222222222222",
				EnvironmentUID: randomUID(t),
			},
			Epoch: 1, Revision: 1, Snapshot: webSnapshot(t, ns.Name),
		},
	}
	if err := admin.Create(ctx, release); err != nil {
		t.Fatal(err)
	}
	if platformOnce.CompareAndSwap(false, true) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: effectsPlatform}}
		if err := admin.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	u, err := testEnv.AddUser(envtest.User{Name: user, Groups: []string{"system:masters"}}, adminConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(u.Config())
	if lose != nil {
		// Next to the wire, as a connection that drops the answer does.
		cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := rt.RoundTrip(req)
				if err == nil && lose(req) {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					return nil, errors.New("the answer was lost")
				}
				return resp, err
			})
		})
	}
	sink := &effectSink{}
	if err := releaseapply.RecordEffects(cfg, sink); err != nil {
		t.Fatal(err)
	}
	barrier.SendAuditIDs(cfg)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writes := &barrier.Store{Client: admin, Namespace: effectsPlatform, Exempt: barrier.ExemptNamespaces(effectsPlatform)}
	rs := &roots.Store{Writes: writes}
	return &effectsFixture{
		applier: &releaseapply.Applier{Client: c, Dynamic: dyn, Reader: admin, Writes: writes, Roots: rs, Generation: 1},
		sink:    sink, release: release, writes: writes, roots: rs,
	}
}

func (f *effectsFixture) apply(t *testing.T) error {
	t.Helper()
	_, err := f.applier.Apply(context.Background(), read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}))
	return err
}

func (f *effectsFixture) rootRecord(t *testing.T, name string) roots.Root {
	t.Helper()
	r, err := f.roots.Get(context.Background(), releaseapply.Environment(f.release))
	if err != nil {
		t.Fatal(err)
	}
	return r.Roots[name]
}

func (f *effectsFixture) liveRoot(t *testing.T, name string) *loopruntimev1.OwnershipRoot {
	t.Helper()
	root := &loopruntimev1.OwnershipRoot{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: name}, root); err != nil {
		t.Fatal(err)
	}
	return root
}

// controllerOf returns the controller reference of the ConfigMap web-config.
func (f *effectsFixture) controllerOf(t *testing.T) *metav1.OwnerReference {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: "web-config"}, cm); err != nil {
		t.Fatal(err)
	}
	return metav1.GetControllerOf(cm)
}

// The root of a revision is created, and its UID is on the environment's record, before any
// object hangs from it; the object's controller is the root, by that UID.
func TestRootIsOnRecordBeforeItsObjects(t *testing.T) {
	f := effectsFor(t, "effects-order", nil)
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	root := f.liveRoot(t, "web-r1")
	if got := f.rootRecord(t, "web-r1").UID; got != root.UID {
		t.Fatalf("the record holds UID %q for web-r1, the root has %q", got, root.UID)
	}
	if ref := f.controllerOf(t); ref == nil || ref.UID != root.UID || ref.Kind != "OwnershipRoot" {
		t.Fatalf("web-config is controlled by %+v, want root web-r1 with UID %s", ref, root.UID)
	}
	created, object := -1, -1
	for i, e := range f.sink.all() {
		switch {
		case e.Resource.Resource == "ownershiproots" && e.Verb == releaseapply.VerbCreate && created < 0:
			created = i
		case e.Resource.Resource == "configmaps" && e.Name == "web-config" && object < 0:
			object = i
		}
	}
	if created < 0 || object < created {
		t.Fatalf("effects %+v: want the root's CREATE before any write of web-config", f.sink.all())
	}
}

// A root whose CREATE was stored and whose UID never reached the record is adopted by its
// UID: the next pass finds it by name, puts its UID on record before any other effect and
// creates no second root (#1465).
func TestRootStoredWithoutItsUIDIsAdopted(t *testing.T) {
	var lost atomic.Int32
	f := effectsFor(t, "effects-lost-root", func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots") && lost.Add(1) == 1
	})
	if err := f.apply(t); err == nil {
		t.Fatal("the pass whose root CREATE lost its answer succeeded, want its error")
	}
	if got := f.rootRecord(t, "web-r1").UID; got != "" {
		t.Fatalf("the record holds UID %q after a CREATE with no answer, want none: the fixture lost nothing", got)
	}
	stored := f.liveRoot(t, "web-r1")
	before := len(f.sink.all())
	if err := f.apply(t); err != nil {
		t.Fatalf("the next pass over a root stored without its UID: %v", err)
	}
	if got := f.rootRecord(t, "web-r1").UID; got != stored.UID {
		t.Fatalf("the record holds UID %q, want the stored root's %s", got, stored.UID)
	}
	for _, e := range f.sink.all()[before:] {
		if e.Resource.Resource == "ownershiproots" {
			t.Fatalf("the next pass wrote the root again: %+v", e)
		}
	}
	if ref := f.controllerOf(t); ref == nil || ref.UID != stored.UID {
		t.Fatalf("web-config is controlled by %+v, want the stored root %s", ref, stored.UID)
	}
}

// A root stored under the name of one of the revision's roots and for something else is not
// adopted: the revision stalls and nothing hangs from it.
func TestRootOfAnotherReleaseIsNotAdopted(t *testing.T) {
	f := effectsFor(t, "effects-foreign-root", nil)
	ctx := context.Background()
	foreign := &loopruntimev1.OwnershipRoot{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "web-r1"},
		Spec: loopruntimev1.OwnershipRootSpec{ReleaseUID: "44444444-4444-4444-4444-444444444444", Component: "web",
			Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("b", 64), Revision: 1},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	if got := f.rootRecord(t, "web-r1").UID; got != "" {
		t.Fatalf("the record adopted a root of another release, UID %q", got)
	}
	stalledWith(t, f, releaseapply.ReasonRootNotOwned)
	if err := admin.Get(ctx, client.ObjectKey{Namespace: f.release.Namespace, Name: "web-config"}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("web-config read %v, want it never created", err)
	}
}

// An object of the snapshot that already exists and is not controlled by one of the
// environment's roots is never written: neither the environment's labels nor its name make it
// the environment's. The revision stalls, and the object keeps what it held.
func TestObjectOfAnotherOwnerIsNotWritten(t *testing.T) {
	for name, owner := range map[string]*metav1.OwnerReference{
		"with the environment's labels and no owner": nil,
		"controlled by a root of another environment": {APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot",
			Name: "web-r1", UID: "55555555-5555-5555-5555-555555555555"},
	} {
		t.Run(name, func(t *testing.T) {
			f := effectsFor(t, "effects-foreign-"+strings.ReplaceAll(strings.Fields(name)[0], "'", ""), nil)
			ctx := context.Background()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "web-config", Labels: map[string]string{
					celldelivery.TenantUIDLabel:      f.release.Spec.Identity.TenantUID,
					celldelivery.ProjectUIDLabel:     f.release.Spec.Identity.ProjectUID,
					celldelivery.EnvironmentUIDLabel: f.release.Spec.Identity.EnvironmentUID,
				}},
				Data: map[string]string{"a": "foreign"},
			}
			if owner != nil {
				yes := true
				owner.Controller = &yes
				cm.OwnerReferences = []metav1.OwnerReference{*owner}
			}
			if err := admin.Create(ctx, cm); err != nil {
				t.Fatal(err)
			}
			if err := f.apply(t); err != nil {
				t.Fatal(err)
			}
			stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
			for _, e := range f.sink.all() {
				if e.Resource.Resource == "configmaps" && e.Name == "web-config" {
					t.Fatalf("the operator wrote an object it does not own: %+v", e)
				}
			}
			live := &corev1.ConfigMap{}
			if err := admin.Get(ctx, client.ObjectKeyFromObject(cm), live); err != nil {
				t.Fatal(err)
			}
			if live.Data["a"] != "foreign" || live.ResourceVersion != cm.ResourceVersion {
				t.Fatalf("web-config %v at %s, want it untouched at %s", live.Data, live.ResourceVersion, cm.ResourceVersion)
			}
		})
	}
}

// stalledWith fails unless the release's status says Stalled for reason.
func stalledWith(t *testing.T, f *effectsFixture, reason string) {
	t.Helper()
	got := read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})
	c := meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != reason {
		t.Fatalf("Stalled condition %+v, want True with reason %s", c, reason)
	}
}

// randomUID is a random version 4 UUID.
func randomUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
