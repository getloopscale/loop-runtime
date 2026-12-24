// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// effectSink keeps every effect recorded.
type effectSink struct {
	mu      sync.Mutex
	effects []releaseapply.Effect
}

func (s *effectSink) Record(e releaseapply.Effect) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.effects = append(s.effects, e)
}

func (s *effectSink) all() []releaseapply.Effect {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]releaseapply.Effect(nil), s.effects...)
}

// named is the one effect of verb on name, failing the test unless there is exactly one.
func (s *effectSink) named(t *testing.T, verb, name string) releaseapply.Effect {
	t.Helper()
	var found []releaseapply.Effect
	for _, e := range s.all() {
		if e.Verb == verb && e.Name == name {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d effects %s %s, want 1: %+v", len(found), verb, name, found)
	}
	return found[0]
}

// operatorClients are the clients of a user whose config, as the cell operator's, passes
// through RecordEffects and then barrier.SendAuditIDs.
func operatorClients(t *testing.T, user string) (client.Client, dynamic.Interface, *effectSink) {
	t.Helper()
	cluster(t)
	u, err := testEnv.AddUser(envtest.User{Name: user, Groups: []string{"system:masters"}}, adminConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(u.Config())
	sink := &effectSink{}
	releaseapply.RecordEffects(cfg, sink)
	barrier.SendAuditIDs(cfg)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, dyn, sink
}

// auditedWrite is a mutating request the API server's audit log holds, at its end.
type auditedWrite struct {
	AuditID    string `json:"auditID"`
	Stage      string `json:"stage"`
	Verb       string `json:"verb"`
	RequestURI string `json:"requestURI"`
	User       struct {
		Username string `json:"username"`
	} `json:"user"`
	ObjectRef struct {
		Resource    string `json:"resource"`
		Namespace   string `json:"namespace"`
		Name        string `json:"name"`
		APIGroup    string `json:"apiGroup"`
		APIVersion  string `json:"apiVersion"`
		Subresource string `json:"subresource"`
	} `json:"objectRef"`
	ResponseStatus struct {
		Code int `json:"code"`
	} `json:"responseStatus"`
}

// auditedWrites are the mutating requests of user that stored or could store something: dry
// runs are left out.
func auditedWrites(t *testing.T, user string) map[string]auditedWrite {
	t.Helper()
	f, err := os.Open(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writes := map[string]auditedWrite{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ev auditedWrite
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("audit event: %v", err)
		}
		if ev.User.Username != user || ev.Stage != barrier.StageResponseComplete || strings.Contains(ev.RequestURI, "dryRun=") {
			continue
		}
		switch ev.Verb {
		case "create", "update", "patch", "delete", "deletecollection":
			writes[ev.AuditID] = ev
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return writes
}

// TestEveryWriteOfTheOperatorIsAnEffect sends every kind of write the cell operator makes
// (create, update, merge patch, apply, a refused create, an attempt of the barrier, a delete
// with preconditions, a delete of a collection, and the release reconciler's finalizer and
// status writes) and holds the effect log to the API server's audit log both ways: every
// write the audit log holds for the operator's user is one effect, with its verb, resource,
// object and code, and every effect is a write the audit log holds.
func TestEveryWriteOfTheOperatorIsAnEffect(t *testing.T) {
	const user = "effect-writer"
	c, dyn, sink := operatorClients(t, user)
	ctx := releaseapply.WithRelease(context.Background(), "release-uid", 7)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "effects-"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	owned := func(name, root string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name, Labels: map[string]string{"effects": "yes"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot", Name: root,
				UID: "00000000-0000-0000-0000-00000000000a", Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true)}}}}
	}

	a := owned("a", "root-a")
	if err := c.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	created := a.DeepCopy()
	a.Data = map[string]string{"k": "v"}
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	before := a.DeepCopy()
	a.Data["k"] = "w"
	if err := c.Patch(ctx, a, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	b := &unstructured.Unstructured{}
	if err := scheme.Convert(owned("b", "root-b"), b, nil); err != nil {
		t.Fatal(err)
	}
	b.SetAPIVersion("v1")
	b.SetKind("ConfigMap")
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(b), client.FieldOwner("effects")); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, owned("a", "root-a")); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create a again: %v, want AlreadyExists", err)
	}
	attempt, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	actx := barrier.WithAuditID(ctx, attempt)
	if err := c.Create(actx, owned("c", "root-a")); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(actx, owned("d", "root-a")); !errors.Is(err, barrier.ErrSecondAttempt) {
		t.Fatalf("second request of one attempt: %v, want ErrSecondAttempt", err)
	}
	if err := c.Create(ctx, owned("e", "root-a"), client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	root := &loopruntimev1.OwnershipRoot{ObjectMeta: metav1.ObjectMeta{Name: "root-x", Namespace: ns.Name},
		Spec: loopruntimev1.OwnershipRootSpec{ReleaseUID: "release-uid", Component: "shop-api", Unit: loopruntimev1.OwnershipUnitComponent,
			Content: strings.Repeat("ab", 32), Revision: 7}}
	if err := c.Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	gvr := schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}
	if err := dyn.Resource(gvr).Namespace(ns.Name).Delete(ctx, root.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: ptr.To(root.UID), ResourceVersion: ptr.To(root.ResourceVersion)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(ns.Name), client.MatchingLabels{"effects": "yes"}); err != nil {
		t.Fatal(err)
	}
	release := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(release)
	rec := reconciler(t, c, c, &recorder{})
	for range 2 {
		if _, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}

	effects := sink.all()
	audited := auditedWrites(t, user)
	byID := map[string]releaseapply.Effect{}
	for _, e := range effects {
		if _, twice := byID[e.AuditID]; twice {
			t.Errorf("two effects under audit ID %s", e.AuditID)
		}
		byID[e.AuditID] = e
		if _, ok := audited[e.AuditID]; !ok {
			t.Errorf("effect %s %s %s/%s (audit ID %q) is not in the audit log", e.Verb, e.Resource, e.Namespace, e.Name, e.AuditID)
		}
	}
	for id, w := range audited {
		e, ok := byID[id]
		if !ok {
			t.Errorf("the audit log holds %s %s %s/%s (audit ID %s), and the effect log does not", w.Verb, w.ObjectRef.Resource, w.ObjectRef.Namespace, w.ObjectRef.Name, id)
			continue
		}
		verb := e.Verb
		if verb == releaseapply.VerbApply {
			verb = releaseapply.VerbPatch
		}
		got := fmt.Sprintf("%s %s/%s/%s %s/%s %s %d", verb, e.Resource.Group, e.Resource.Version, e.Resource.Resource, e.Namespace, e.Name, e.Subresource, e.Code)
		want := fmt.Sprintf("%s %s/%s/%s %s/%s %s %d", w.Verb, w.ObjectRef.APIGroup, w.ObjectRef.APIVersion, w.ObjectRef.Resource, w.ObjectRef.Namespace, w.ObjectRef.Name, w.ObjectRef.Subresource, w.ResponseStatus.Code)
		if got != want {
			t.Errorf("audit ID %s: effect %q, audit log %q", id, got, want)
		}
	}
	if len(audited) < 11 {
		t.Errorf("the audit log holds %d writes of %s, want at least the 11 sent", len(audited), user)
	}

	var creates []string
	for _, e := range effects {
		if e.Verb == releaseapply.VerbCreate && e.Name == "a" {
			creates = append(creates, fmt.Sprintf("%s %d %s %s %d", e.Outcome, e.Code, e.Root, e.ReleaseUID, e.Revision))
		}
	}
	// The create, then the create refused because a exists.
	if want := []string{"stored 201 root-a release-uid 7", "refused 409 root-a release-uid 7"}; fmt.Sprint(creates) != fmt.Sprint(want) {
		t.Errorf("creates of a: %q, want %q", creates, want)
	}
	if e := sink.named(t, releaseapply.VerbUpdate, "a"); e.PreconditionUID != created.UID || e.PreconditionResourceVersion != created.ResourceVersion {
		t.Errorf("update a: precondition %s at %s, want %s at %s", e.PreconditionUID, e.PreconditionResourceVersion, created.UID, created.ResourceVersion)
	}
	if e := sink.named(t, releaseapply.VerbPatch, "a"); e.Outcome != releaseapply.OutcomeStored {
		t.Errorf("patch a: %+v, want stored", e)
	}
	if e := sink.named(t, releaseapply.VerbApply, "b"); e.Root != "root-b" || e.Outcome != releaseapply.OutcomeStored {
		t.Errorf("apply b: %+v, want stored under root-b", e)
	}
	if e := sink.named(t, releaseapply.VerbCreate, "c"); e.Attempt != attempt || e.AuditID != attempt {
		t.Errorf("create c: attempt %q, audit ID %q, want both %s", e.Attempt, e.AuditID, attempt)
	}
	for _, e := range effects {
		if e.Name == "d" || e.Name == "e" {
			t.Errorf("effect %s %s: neither the second request of an attempt nor a dry run is sent as a write", e.Verb, e.Name)
		}
	}
	if e := sink.named(t, releaseapply.VerbDelete, "root-x"); e.Root != "root-x" || e.PreconditionUID != root.UID || e.PreconditionResourceVersion != root.ResourceVersion {
		t.Errorf("delete root-x: %+v, want the root itself with precondition %s at %s", e, root.UID, root.ResourceVersion)
	}
	if e := sink.named(t, releaseapply.VerbDeleteCollection, ""); e.Resource.Resource != "configmaps" || e.Namespace != ns.Name {
		t.Errorf("delete collection: %+v", e)
	}
	var status, finalizer int
	for _, e := range effects {
		if e.Resource.Resource == "environmentreleases" && e.Verb == releaseapply.VerbApply && e.Name == release.Name && e.Namespace == release.Namespace {
			if e.Subresource == "status" {
				status++
			} else {
				finalizer++
			}
			if e.PreconditionUID != release.UID || e.PreconditionResourceVersion == "" {
				t.Errorf("write of the release: precondition %s at %q, want its UID and a resourceVersion", e.PreconditionUID, e.PreconditionResourceVersion)
			}
		}
	}
	if status != 1 || finalizer != 1 {
		t.Errorf("the reconciler's writes: %d of the finalizer and %d of the status, want 1 each", finalizer, status)
	}
}

// TestCreateRefusedIsARefusedEffect: a definite 4xx answer is a refused effect with its code.
func TestCreateRefusedIsARefusedEffect(t *testing.T) {
	c, _, sink := operatorClients(t, "effect-refused")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "effects-"}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns.Name}}
	if err := c.Create(context.Background(), cm.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), cm.DeepCopy()); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("second create: %v, want AlreadyExists", err)
	}
	var outcomes []string
	for _, e := range sink.all() {
		outcomes = append(outcomes, fmt.Sprintf("%s %d", e.Outcome, e.Code))
	}
	if want := []string{"stored 201", "refused 409"}; fmt.Sprint(outcomes) != fmt.Sprint(want) {
		t.Errorf("outcomes %v, want %v", outcomes, want)
	}
}

// TestAWriteWithoutADefiniteAnswerIsIndeterminate: a 503, a 408 and a connection closed
// before any answer leave the write's fate unknown, and the effect says so.
func TestAWriteWithoutADefiniteAnswerIsIndeterminate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(w http.ResponseWriter)
		code   int
	}{
		{"service unavailable", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, http.StatusServiceUnavailable},
		{"request timeout", func(w http.ResponseWriter) { w.WriteHeader(http.StatusRequestTimeout) }, http.StatusRequestTimeout},
		{"connection closed", func(w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tc.answer(w) }))
			defer srv.Close()
			cfg := &rest.Config{Host: srv.URL}
			sink := &effectSink{}
			releaseapply.RecordEffects(cfg, sink)
			barrier.SendAuditIDs(cfg)
			dyn, err := dynamic.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "a"}}}
			if _, err := dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace("n").Create(context.Background(), obj, metav1.CreateOptions{}); err == nil {
				t.Fatal("the create succeeded")
			}
			effects := sink.all()
			if len(effects) != 1 || effects[0].Outcome != releaseapply.OutcomeIndeterminate || effects[0].Code != tc.code ||
				effects[0].Verb != releaseapply.VerbCreate || effects[0].Name != "a" || effects[0].Namespace != "n" {
				t.Errorf("effects %+v, want one indeterminate create of n/a with code %d", effects, tc.code)
			}
		})
	}
}

// TestAForeignControllerIsNoRoot: only a controller reference to an OwnershipRoot names the
// root of a write; another controller, or a root that is not the controller, does not.
func TestAForeignControllerIsNoRoot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL}
	sink := &effectSink{}
	releaseapply.RecordEffects(cfg, sink)
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("ConfigMap")
	obj.SetName("a")
	obj.SetOwnerReferences([]metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "1", Controller: ptr.To(true)},
		{APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot", Name: "root", UID: "2"},
	})
	// The fake server answers with no body, which the client cannot decode: only the effect
	// matters here.
	_, _ = dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace("n").Create(context.Background(), obj, metav1.CreateOptions{})
	if effects := sink.all(); len(effects) != 1 || effects[0].Root != "" {
		t.Errorf("effects %+v, want one with no root", effects)
	}
}
