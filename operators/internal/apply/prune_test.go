// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testOwner = "owner-1"

var (
	gvkConfigMapTest  = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	gvkMiddlewareTest = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
)

type child struct {
	gvk      schema.GroupVersionKind
	name     string
	uid      string
	labelled bool
	revision string
	op       string
	ctrl     bool
}

func (c child) object() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(c.gvk)
	u.SetNamespace("env")
	u.SetName(c.name)
	u.SetUID(typesUID(c.uid))
	labels := map[string]string{}
	if c.labelled {
		labels[LabelOwnerUID] = testOwner
	}
	if c.revision != "" {
		labels[LabelRevision] = c.revision
	}
	u.SetLabels(labels)
	if c.op != "" {
		u.SetAnnotations(map[string]string{AnnotationOperation: c.op})
	}
	if c.ctrl {
		yes := true
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "u-rs", Controller: &yes}})
	}
	return u
}

func record(gvk schema.GroupVersionKind, resource, name, uid string, revision int64) *Record {
	return &Record{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Resource: resource, Namespace: "env", Name: name,
		UID: typesUID(uid), OwnerUID: testOwner, Revision: revision, Operation: "op-" + name}
}

func pruneFixture(t *testing.T, children []child, records []*Record) (*Applier, client.Client) {
	return pruneFixtureWith(t, fake.NewClientBuilder().Build(), children, records)
}

func pruneFixtureWith(t *testing.T, c client.Client, children []child, records []*Record) (*Applier, client.Client) {
	t.Helper()
	ctx := context.Background()
	for _, ch := range children {
		if err := c.Create(ctx, ch.object()); err != nil {
			t.Fatal(err)
		}
	}
	j := newJournal(t, c)
	authorize(t, j, 10)
	for i, rec := range records {
		if err := j.Complete(ctx, "rec-"+string(rune('a'+i)), rec); err != nil {
			t.Fatal(err)
		}
	}
	return &Applier{Writer: c, Reader: c, Journal: j, Identity: testIdentity, Owner: Owner{UID: testOwner, Revision: 10}, Generation: 1}, c
}

// Codex on #1074: the old prune took an annotation or a label for ownership and deleted by
// the UID read at that moment, so an object recreated under the same name (with the old
// marks copied), a child a newer revision wrote, a derived object or a platform object could
// be deleted. Only a recorded UID of this owner, under the same REST identity, written by no
// newer revision, with a contract that lets the operator delete it, is deleted.
func TestPruneDeletesOnlyWhatTheJournalProvesThisOwnerCreated(t *testing.T) {
	ctx := context.Background()
	children := []child{
		{gvk: gvkServiceTest, name: "retired", uid: "u-retired", labelled: true, revision: "9", op: "op-retired"},
		{gvk: gvkServiceTest, name: "replaced", uid: "u-replacement", labelled: true, revision: "9", op: "op-replaced"},
		{gvk: gvkServiceTest, name: "newer", uid: "u-newer", labelled: true, revision: "11", op: "op-newer"},
		{gvk: gvkServiceTest, name: "derived", uid: "u-derived", labelled: true, revision: "9", ctrl: true},
		{gvk: gvkServiceTest, name: "protected", uid: "u-protected", labelled: true, revision: "9"},
		{gvk: gvkServiceTest, name: "desired", uid: "u-desired", labelled: true, revision: "10"},
		{gvk: gvkServiceTest, name: "foreign", uid: "u-foreign"},
		{gvk: gvkConfigMapTest, name: "platform", uid: "u-platform", labelled: true, revision: "9"},
	}
	records := []*Record{
		record(gvkServiceTest, "services", "retired", "u-retired", 9),
		// The journal confirmed the object that was replaced, not its replacement.
		record(gvkServiceTest, "services", "replaced", "u-original", 9),
		record(gvkServiceTest, "services", "newer", "u-newer", 11),
		record(gvkServiceTest, "services", "derived", "u-derived", 9),
		record(gvkServiceTest, "services", "protected", "u-protected", 9),
		record(gvkServiceTest, "services", "desired", "u-desired", 10),
		record(gvkConfigMapTest, "configmaps", "platform", "u-platform", 9),
	}
	a, c := pruneFixture(t, children, records)
	desired := []Desired{{Object: child{gvk: gvkServiceTest, name: "desired"}.object()}}
	// Revision 9 still serves: its inventory protects "protected" from every writer.
	if err := a.Journal.Serve(ctx, 1, 9, ProtectServed, []types.UID{"u-protected"}); err != nil {
		t.Fatal(err)
	}

	residues, err := a.Prune(ctx, "env", desired)
	if err != nil {
		t.Fatal(err)
	}
	exists := func(gvk schema.GroupVersionKind, name string) bool {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		err := c.Get(ctx, client.ObjectKey{Namespace: "env", Name: name}, u)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	if exists(gvkServiceTest, "retired") {
		t.Error("the retired child, recorded for this owner, was not deleted")
	}
	for _, name := range []string{"replaced", "newer", "derived", "protected", "desired", "foreign"} {
		if !exists(gvkServiceTest, name) {
			t.Errorf("Service %s was deleted", name)
		}
	}
	if !exists(gvkConfigMapTest, "platform") {
		t.Error("the platform ConfigMap (ApplyNone) was deleted")
	}

	var got []string
	for _, r := range residues {
		got = append(got, r.Ref.Name)
	}
	sort.Strings(got)
	if want := []string{"derived", "newer", "platform", "protected", "replaced"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("residues %v, want %v (%v)", got, want, residues)
	}
	for _, r := range residues {
		t.Logf("kept %s", r)
	}
}

func TestAbsenceIsConfirmedOnlyForAClosingGeneration(t *testing.T) {
	ctx := context.Background()
	a, _ := pruneFixture(t, nil, nil)
	if _, _, err := a.ConfirmAbsence(ctx, "env"); !errors.Is(err, ErrNotClosing) {
		t.Errorf("absence of an open generation: err = %v, want ErrNotClosing", err)
	}
}

// A CREATE recorded before the generation closed, admitted by the create-uid webhook, with
// the object absent and no audit event, keeps absence unconfirmed however long ago it
// started. One the webhook never admitted is aborted: no request of it can be admitted after
// that, so absence holds.
func TestAbsenceWaitsForAnAdmittedCreateWithoutEvidence(t *testing.T) {
	ctx := context.Background()
	a, _ := pruneFixture(t, nil, nil)
	pending := createOp()
	pending.Generation, pending.Revision = 1, 10
	unsent := createOp()
	unsent.ID, unsent.Ref.Name, unsent.Generation, unsent.Revision = "op-unsent", "unsent", 1, 10
	for _, o := range []Operation{pending, unsent} {
		if err := a.Journal.Begin(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Journal.Admit(ctx, Admission{Operation: pending.ID, Resource: "services", Namespace: "env", Name: "web", UID: "u-stored-maybe"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	a.Audit = staticAudit{}
	absent, _, err := a.ConfirmAbsence(ctx, "env")
	if absent || !errors.Is(err, ErrIndeterminate) {
		t.Fatalf("absent=%v err=%v, want unconfirmed and indeterminate", absent, err)
	}
	open, err := a.Journal.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].ID != pending.ID {
		t.Fatalf("pending %+v, want only the admitted CREATE (the unsent one aborted)", open)
	}
	// The audit log shows the request refused: now absence holds.
	a.Audit = staticAudit{pending.ID: {event(pending, StageResponseComplete, 403)}}
	absent, residues, err := a.ConfirmAbsence(ctx, "env")
	if err != nil || !absent {
		t.Fatalf("absent=%v residues=%v err=%v, want absence confirmed", absent, residues, err)
	}
}

// A Pod of a ReplicaSet of a Deployment the owner created keeps absence unconfirmed, though
// neither carries a mark of the owner.
func TestAbsenceCountsWhatIsDerivedFromTheOwnersObjects(t *testing.T) {
	ctx := context.Background()
	yes := true
	deploy := child{gvk: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, name: "web", uid: "u-deploy"}
	a, c := pruneFixture(t, []child{deploy}, []*Record{record(deploy.gvk, "deployments", "web", "u-deploy", 1)})
	rs := child{gvk: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"}, name: "web-1", uid: "u-rs"}.object()
	rs.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "u-deploy", Controller: &yes}})
	pod := child{gvk: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, name: "web-1-a", uid: "u-pod"}.object()
	pod.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-1", UID: "u-rs", Controller: &yes}})
	if err := c.Delete(ctx, deploy.object()); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*unstructured.Unstructured{rs, pod} {
		if err := c.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	absent, residues, err := a.ConfirmAbsence(ctx, "env")
	if err != nil {
		t.Fatal(err)
	}
	if absent || len(residues) != 2 {
		t.Errorf("absent=%v residues=%v, want the ReplicaSet and the Pod", absent, residues)
	}
}

type staticAudit map[string][]AuditEvent

func (s staticAudit) Events(_ context.Context, id string) ([]AuditEvent, error) { return s[id], nil }
