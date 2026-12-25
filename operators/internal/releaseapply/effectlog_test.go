// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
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
	c, dyn, sink, _ := operatorConfig(t, user)
	return c, dyn, sink
}

// operatorConfig is operatorClients with the config they are built from.
func operatorConfig(t *testing.T, user string) (client.Client, dynamic.Interface, *effectSink, *rest.Config) {
	t.Helper()
	cluster(t)
	u, err := testEnv.AddUser(envtest.User{Name: user, Groups: []string{"system:masters"}}, adminConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(u.Config())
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
	return c, dyn, sink, cfg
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
	// RequestObject is what the request sent, an array for a JSON patch; for a delete with a
	// body, its DeleteOptions.
	RequestObject json.RawMessage `json:"requestObject"`
}

// auditedWrites are the mutating requests of user that stored or could store something: dry
// runs are left out. The dry run of a delete is in its DeleteOptions, which the API server
// takes from the body, or from the query without one; any other write takes it from the
// query. It fails the test on two requests under one audit ID.
func auditedWrites(t *testing.T, user string) map[string]auditedWrite {
	t.Helper()
	f, err := os.Open(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writes := map[string]auditedWrite{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var ev auditedWrite
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("audit event: %v", err)
		}
		if ev.User.Username != user || ev.Stage != barrier.StageResponseComplete {
			continue
		}
		switch ev.Verb {
		case "delete", "deletecollection":
			// The API server logs the DeleteOptions of a delete with a body; without one, they
			// come from the query.
			var opts struct {
				DryRun []string `json:"dryRun"`
			}
			if len(ev.RequestObject) > 0 {
				if err := json.Unmarshal(ev.RequestObject, &opts); err != nil {
					t.Fatalf("the options of delete %s: %v", ev.AuditID, err)
				}
			} else if dryRunQuery(t, ev.RequestURI) {
				continue
			}
			if len(opts.DryRun) > 0 {
				continue
			}
		case "create", "update", "patch":
			if dryRunQuery(t, ev.RequestURI) {
				continue
			}
		default:
			continue
		}
		if prev, twice := writes[ev.AuditID]; twice {
			t.Errorf("two requests under audit ID %s: %s %s and %s %s", ev.AuditID, prev.Verb, prev.RequestURI, ev.Verb, ev.RequestURI)
		}
		writes[ev.AuditID] = ev
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return writes
}

// dryRunQuery reports whether the query of a request URI asks for a dry run.
func dryRunQuery(t *testing.T, uri string) bool {
	t.Helper()
	u, err := url.ParseRequestURI(uri)
	if err != nil {
		t.Fatalf("request URI %q: %v", uri, err)
	}
	return u.Query().Get("dryRun") != ""
}

// TestEveryWriteOfTheOperatorIsAnEffect sends every kind of write the cell operator makes
// (create, update, merge patch, apply, a refused create, an attempt of the barrier, a delete
// with preconditions, a delete of a collection, and the release reconciler's finalizer and
// status writes) and holds the effect log to the API server's audit log both ways: every
// write the audit log holds for the operator's user is one effect, with its verb, resource,
// object and code, and every effect is a write the audit log holds.
func TestEveryWriteOfTheOperatorIsAnEffect(t *testing.T) {
	const user = "effect-writer"
	c, dyn, sink, effectConfig := operatorConfig(t, user)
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
	// A delete takes its options from the body: dryRun in the query of a delete with a body
	// deletes for real, and dryRun in the body deletes nothing.
	for _, name := range []string{"f", "g"} {
		if err := c.Create(ctx, owned(name, "root-a")); err != nil {
			t.Fatal(err)
		}
	}
	kube, err := kubernetes.NewForConfig(effectConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := kube.CoreV1().RESTClient().Delete().AbsPath("/api/v1/namespaces", ns.Name, "configmaps", "f").Param("dryRun", "All").
		SetHeader("Content-Type", "application/json").Body([]byte(`{"kind":"DeleteOptions","apiVersion":"v1"}`)).Do(ctx).Error(); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, owned("g", "root-a"), client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "f"}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("f after a delete with dryRun in its query and options in its body: %v, want it deleted", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "g"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("g after a dry run delete: %v, want it kept", err)
	}
	if err := c.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(ns.Name), client.MatchingLabels{"effects": "yes"}); err != nil {
		t.Fatal(err)
	}
	release := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(release)
	rec := reconciler(t, c, c, &recorder{})
	rctx := releaseapply.WithRelease(context.Background(), release.UID, release.Spec.Revision)
	for range 2 {
		if _, err := rec.Reconcile(rctx, reconcile.Request{NamespacedName: key}); err != nil {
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
	if len(audited) < 14 {
		t.Errorf("the audit log holds %d writes of %s, want at least the 14 sent", len(audited), user)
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
		if e.Name == "d" || e.Name == "e" || e.Verb == releaseapply.VerbDelete && e.Name == "g" {
			t.Errorf("effect %s %s: neither the second request of an attempt nor a dry run is sent as a write", e.Verb, e.Name)
		}
	}
	if e := sink.named(t, releaseapply.VerbDelete, "f"); e.Outcome != releaseapply.OutcomeStored {
		t.Errorf("delete f with dryRun in its query only: %+v, want a stored effect", e)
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
			if e.ReleaseUID != release.UID || e.Revision != release.Spec.Revision {
				t.Errorf("write of the release: effect of release %s revision %d, want %s revision %d", e.ReleaseUID, e.Revision, release.UID, release.Spec.Revision)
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

// fakeServer answers every request with code, or closes the connection when code is 0, and
// serves under prefix.
func fakeServer(t *testing.T, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if code == 0 {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// effectClient is an HTTP client of cfg, through the effect log and the barrier's transport.
func effectClient(t *testing.T, cfg *rest.Config) (*http.Client, *effectSink) {
	t.Helper()
	sink := &effectSink{}
	if err := releaseapply.RecordEffects(cfg, sink); err != nil {
		t.Fatal(err)
	}
	barrier.SendAuditIDs(cfg)
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return hc, sink
}

func send(ctx context.Context, hc *http.Client, method, url, contentType, body string) error {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return err
	}
	if body == "" {
		req.Body, req.GetBody, req.ContentLength = http.NoBody, nil, 0
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

const rootRef = `{"apiVersion":"runtime.getloopscale.com/v1","kind":"OwnershipRoot","name":"root","uid":"2","controller":true}`

// TestEffectReadsWhatTheWriteSends: each kind of body names its object, its preconditions
// and its root as the API server reads them.
func TestEffectReadsWhatTheWriteSends(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, contentType, body string
		code                                  int
		want                                  string
	}{
		{"an apply in YAML with a charset", http.MethodPatch, "/api/v1/namespaces/n/configmaps/a", "application/apply-patch+yaml; charset=utf-8",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  uid: u1\n  resourceVersion: \"7\"\n  ownerReferences:\n  - " + rootRef + "\n", 200,
			"apply n/a u1@7 root=root stored"},
		{"a JSON patch with test operations", http.MethodPatch, "/api/v1/namespaces/n/configmaps/a", "application/json-patch+json",
			`[{"op":"test","path":"/metadata/uid","value":"u1"},{"op":"test","path":"/metadata/resourceVersion","value":"7"},{"op":"remove","path":"/metadata/finalizers/0"}]`, 200,
			"patch n/a u1@7 root= stored"},
		{"a strategic merge patch that removes the root reference", http.MethodPatch, "/api/v1/namespaces/n/configmaps/a", "application/strategic-merge-patch+json",
			`{"metadata":{"ownerReferences":[{"$patch":"delete","apiVersion":"runtime.getloopscale.com/v1","kind":"OwnershipRoot","name":"root","uid":"2","controller":true}]}}`, 200,
			"patch n/a @ root= stored"},
		{"a foreign controller and a root that is not the controller", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json",
			`{"metadata":{"name":"a","ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"rs","uid":"1","controller":true},{"apiVersion":"runtime.getloopscale.com/v1","kind":"OwnershipRoot","name":"root","uid":"2"}]}}`, 201,
			"create n/a @ root= stored"},
		{"a create that copies the UID of another object", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json",
			`{"metadata":{"name":"a","uid":"u-other"}}`, 201,
			"create n/a @ root= stored"},
		{"an eviction with preconditions", http.MethodPost, "/api/v1/namespaces/n/pods/p/eviction", "application/json",
			`{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"p"},"deleteOptions":{"preconditions":{"uid":"u1","resourceVersion":"7"}}}`, 201,
			"create n/p u1@7 root= stored"},
		{"a delete of a root without a body", http.MethodDelete, "/apis/runtime.getloopscale.com/v1/namespaces/n/ownershiproots/r1", "", "", 200,
			"delete n/r1 @ root=r1 stored"},
		{"a delete with preconditions in its query", http.MethodDelete, "/api/v1/namespaces/n/configmaps/a?uid=u1&resourceVersion=7", "", "", 200,
			"delete n/a u1@7 root= stored"},
		{"a delete whose options name a dry run in the wrong case", http.MethodDelete, "/api/v1/namespaces/n/configmaps/a", "application/json",
			`{"apiVersion":"v1","kind":"DeleteOptions","DryRun":["All"]}`, 200,
			"delete n/a @ root= stored"},
		{"a delete with preconditions and no kind", http.MethodDelete, "/api/v1/namespaces/n/configmaps/a", "application/json",
			`{"preconditions":{"uid":"u1","resourceVersion":"7"}}`, 200,
			"delete n/a u1@7 root= stored"},
		{"a create of a namespace", http.MethodPost, "/api/v1/namespaces", "application/json", `{"metadata":{"name":"foo"}}`, 201,
			"create /foo @ root= stored"},
		{"a delete of a namespace", http.MethodDelete, "/api/v1/namespaces/foo", "", "", 200,
			"delete /foo @ root= stored"},
		{"a delete of a collection refused after it started", http.MethodDelete, "/api/v1/namespaces/n/configmaps", "application/json", `{}`, 409,
			"deletecollection n/ @ root= indeterminate"},
		{"a 503", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`, 503,
			"create n/a @ root= indeterminate"},
		{"a 408", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`, 408,
			"create n/a @ root= indeterminate"},
		{"a 409", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`, 409,
			"create n/a @ root= refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := fakeServer(t, tc.code)
			hc, sink := effectClient(t, &rest.Config{Host: srv.URL})
			if err := send(context.Background(), hc, tc.method, srv.URL+tc.path, tc.contentType, tc.body); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range sink.all() {
				got = append(got, fmt.Sprintf("%s %s/%s %s@%s root=%s %s", e.Verb, e.Namespace, e.Name, e.PreconditionUID, e.PreconditionResourceVersion, e.Root, e.Outcome))
			}
			if fmt.Sprint(got) != fmt.Sprint([]string{tc.want}) {
				t.Errorf("effects %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAWriteTheLogCannotReadIsNotSent: a write the effect log cannot account for is refused
// before it leaves, so it never escapes the log.
func TestAWriteTheLogCannotReadIsNotSent(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, contentType, body string
	}{
		{"a body of an unknown media type", http.MethodPatch, "/api/v1/namespaces/n/configmaps/a", "application/apply-patch+cbor", "\xa0"},
		{"a create with a generated name", http.MethodPost, "/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"generateName":"worker-"}}`},
		{"a request for no resource", http.MethodPost, "/healthz", "application/json", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reached atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); w.WriteHeader(http.StatusOK) }))
			defer srv.Close()
			hc, sink := effectClient(t, &rest.Config{Host: srv.URL})
			err := send(context.Background(), hc, tc.method, srv.URL+tc.path, tc.contentType, tc.body)
			if !errors.Is(err, releaseapply.ErrUnrecordable) || reached.Load() != 0 || len(sink.all()) != 0 {
				t.Errorf("error %v, %d requests reached the server, %d effects; want ErrUnrecordable and nothing sent", err, reached.Load(), len(sink.all()))
			}
		})
	}
}

// TestAServerUnderAPathIsRecorded: a server whose URL has a path (a gateway in front of the
// cell) serves the API under it, and every write under it is an effect.
func TestAServerUnderAPathIsRecorded(t *testing.T) {
	srv := fakeServer(t, http.StatusCreated)
	hc, sink := effectClient(t, &rest.Config{Host: srv.URL + "/clusters/cell-a"})
	if err := send(context.Background(), hc, http.MethodPost, srv.URL+"/clusters/cell-a/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`); err != nil {
		t.Fatal(err)
	}
	if effects := sink.all(); len(effects) != 1 || effects[0].Name != "a" || effects[0].Resource.Resource != "configmaps" {
		t.Errorf("effects %+v, want the create of n/a", effects)
	}
}

// TestAnAttemptWithoutAnswerIsIndeterminateUnderItsID: the lost answer of an attempt leaves
// an indeterminate effect under the attempt's ID, the key the barrier resolves it by.
func TestAnAttemptWithoutAnswerIsIndeterminateUnderItsID(t *testing.T) {
	srv := fakeServer(t, 0)
	hc, sink := effectClient(t, &rest.Config{Host: srv.URL})
	id, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if err := send(barrier.WithAuditID(context.Background(), id), hc, http.MethodPost, srv.URL+"/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`); err == nil {
		t.Fatal("the create got an answer")
	}
	if effects := sink.all(); len(effects) != 1 || effects[0].Attempt != id || effects[0].AuditID != id || effects[0].Code != 0 || effects[0].Outcome != releaseapply.OutcomeIndeterminate {
		t.Errorf("effects %+v, want one indeterminate effect of attempt %s under its ID, with no code", effects, id)
	}
}

// TestEachRequestSentAgainIsAnEffect: a transport the config wrapped before the log, which
// sends a request again after a 503, sends two requests, and each one is an effect.
func TestEachRequestSentAgainIsAnEffect(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL, WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := rt.RoundTrip(req)
			if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
				return resp, err
			}
			_ = resp.Body.Close()
			again := req.Clone(req.Context())
			if again.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
			return rt.RoundTrip(again)
		})
	}}
	sink := &effectSink{}
	if err := releaseapply.RecordEffects(cfg, sink); err != nil {
		t.Fatal(err)
	}
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := send(context.Background(), hc, http.MethodPost, srv.URL+"/api/v1/namespaces/n/configmaps", "application/json", `{"metadata":{"name":"a"}}`); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range sink.all() {
		got = append(got, fmt.Sprintf("%d %s", e.Code, e.Outcome))
	}
	if want := []string{"503 indeterminate", "201 stored"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("effects %v, want %v", got, want)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// closeCounter is a body that counts its closes.
type closeCounter struct {
	io.Reader
	closes atomic.Int32
}

func (c *closeCounter) Close() error { c.closes.Add(1); return nil }

// TestARefusedWriteClosesItsBody: a transport closes the body of a request it does not send.
func TestARefusedWriteClosesItsBody(t *testing.T) {
	srv := fakeServer(t, http.StatusOK)
	hc, _ := effectClient(t, &rest.Config{Host: srv.URL})
	body := &closeCounter{Reader: strings.NewReader(`{}`)}
	req, err := http.NewRequest(http.MethodPatch, srv.URL+"/api/v1/namespaces/n/configmaps/a", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	if _, err := hc.Do(req); !errors.Is(err, releaseapply.ErrUnrecordable) {
		t.Fatalf("a write whose body cannot be read again: %v, want ErrUnrecordable", err)
	}
	if n := body.closes.Load(); n == 0 {
		t.Errorf("the body of the refused write was closed %d times, want it closed", n)
	}
}
