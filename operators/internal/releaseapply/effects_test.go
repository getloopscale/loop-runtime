// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/webhooktest"
)

// effectsPlatform is the namespace of the barrier's records in these tests.
const effectsPlatform = "loop-runtime-system"

// webSnapshot is a snapshot of one component root, web, and one PodDisruptionBudget of
// namespace hanging from it, in the canonical encoding the cell reads.
func webSnapshot(t *testing.T, namespace string) []byte {
	return snapshotOf(t, []string{"web"}, map[string]any{"a": "1"}, namespace)
}

// snapshotOf is a snapshot of the component roots named, and the PodDisruptionBudget
// web-config of namespace selecting the labels data, hanging from root web. A kind the
// renderer emits: the cell refuses a snapshot of any other.
func snapshotOf(t *testing.T, rootNames []string, data map[string]any, namespace string) []byte {
	t.Helper()
	var rs []celldelivery.SnapshotRoot
	for _, name := range rootNames {
		rs = append(rs, celldelivery.SnapshotRoot{Name: name, Unit: loopruntimev1.OwnershipUnitComponent,
			Content: strings.Repeat("a", 64), RefersTo: []string{}})
	}
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         rs,
		Objects: []celldelivery.SnapshotObject{{Root: "web", Manifest: map[string]any{
			"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": map[string]any{"name": "web-config", "namespace": namespace},
			"spec": map[string]any{"selector": map[string]any{"matchLabels": data}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// faults change what the operator's connection does with a request, next to the wire.
type faults struct {
	// refuse, when it answers an error, keeps the request from being sent.
	refuse func(req *http.Request) error
	// lose sends the request and drops its answer.
	lose func(req *http.Request) bool
	// snapshot, when set, is the release's snapshot for its namespace.
	snapshot func(namespace string) []byte
	// denyRoots makes an admission webhook refuse every CREATE of a root in the namespace,
	// after the barrier admitted it.
	denyRoots bool
	// runNamespace makes the registration authorize a second namespace of the environment,
	// its Run one, next to the release's.
	runNamespace bool
}

// effectsFixture is an Applier for a release, the operator's effects, and the records.
type effectsFixture struct {
	applier *releaseapply.Applier
	// events are what the applier reports on the release.
	events  *events.FakeRecorder
	sink    *effectSink
	release *loopruntimev1.EnvironmentRelease
	writes  *barrier.Store
	roots   *roots.Store
	// operator is the operator's client, through the barrier like its effects.
	operator client.Client
	// namespaces are the namespaces the environment's registration authorizes.
	namespaces []string
}

// effectsOperator is the user the effects write as, which the barrier fences.
const effectsOperator = "effects-operator"

// effectsSubject is the effects operator as the holds bind it.
var effectsSubject = rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: effectsOperator}

var (
	barrierOnce sync.Once
	barrierErr  error
	// operatorBase is the effects operator's config, before any fault.
	operatorBase *rest.Config
)

// startBarrier creates the records' namespace and serves the barrier, registered as the cell
// registers it for the operator, with the roots' admission: the effects' writes are attempts
// the barrier admits, like in a cell.
func startBarrier(t *testing.T) {
	t.Helper()
	cluster(t)
	barrierOnce.Do(func() { barrierErr = serveBarrier(t) })
	if barrierErr != nil {
		t.Fatal(barrierErr)
	}
}

func serveBarrier(t *testing.T) error {
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: effectsPlatform}}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	u, err := testEnv.AddUser(envtest.User{Name: effectsOperator, Groups: []string{"system:masters"}}, adminConfig)
	if err != nil {
		return err
	}
	operatorBase = rest.CopyConfig(u.Config())
	exempt := barrier.ExemptNamespaces(effectsPlatform)
	handler, err := barrier.Handler(barrier.WebhookConfig{
		Writer:     effectsOperator,
		Record:     &barrier.Store{Client: admin, Namespace: effectsPlatform, Exempt: exempt, Admissible: roots.Admissible},
		Namespaces: admin,
		Evidence:   &barrier.Store{Client: admin, Namespace: effectsPlatform, Exempt: exempt},
		Environment: func(ctx context.Context, ns string) (string, bool, error) {
			n := &corev1.Namespace{}
			if err := admin.Get(ctx, client.ObjectKey{Name: ns}, n); err != nil {
				return "", false, err
			}
			env, ok := n.Labels[barrier.EnvironmentLabel]
			return env, ok, nil
		},
	})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/barrier", handler)
	mux.HandleFunc("/deny", denyAll)
	mux.HandleFunc("/deny-release-updates", denyReleaseUpdates)
	// The server lives as long as the process: the API server keeps calling it.
	srv := webhooktest.Serve(noCleanup{t}, mux)
	url, deny, denyUpdates := srv.Base+"/barrier", srv.Base+"/deny", srv.Base+"/deny-release-updates"
	hooks := barrier.Webhooks(admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: srv.CA}, []string{effectsOperator}, effectsPlatform)
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(10)
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "deny-roots.effects.test", ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &deny, CABundle: srv.CA},
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{loopruntimev1.GroupVersion.Group}, APIVersions: []string{"*"}, Resources: []string{"ownershiproots"}},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{denyRootsLabel: "true"}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}, admissionregistrationv1.ValidatingWebhook{
		Name: "deny-release-updates.effects.test", ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &denyUpdates, CABundle: srv.CA},
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{loopruntimev1.GroupVersion.Group}, APIVersions: []string{"*"}, Resources: []string{"environmentreleases"}},
		}},
		FailurePolicy: &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	if err := admin.Create(ctx, &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "effects-barrier"}, Webhooks: hooks,
	}); err != nil {
		return err
	}
	// Ready once it refuses a write of the operator that names no attempt. A dry run would
	// pass: the barrier records nothing for one.
	probe := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "effects-probe", Labels: map[string]string{barrier.EnvironmentLabel: "probe"}}}
	if err := admin.Create(ctx, probe); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	operator, err := client.New(operatorBase, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: probe.Name, Name: "probe"}}
		err := operator.Create(ctx, cm)
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName) {
			return nil
		}
		if err == nil {
			if err := admin.Delete(ctx, cm); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the barrier never refused the operator's write that names no attempt: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// denyRootsLabel marks a namespace whose roots' CREATEs the deny webhook refuses.
const denyRootsLabel = "effects.test/deny-roots"

// denyAll refuses every request it is sent.
func denyAll(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "not an admission review", http.StatusBadRequest)
		return
	}
	review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: false,
		Result: &metav1.Status{Code: http.StatusForbidden, Message: "denied by the test"}}
	review.Request = nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

// deniedReleaseUpdates is the namespace whose release updates by the operator the
// deny-release-updates webhook refuses, after the barrier admitted them; none when nil. It is
// read when the request arrives, so a test turns the refusal on and off with no write to the
// release or its namespace.
var deniedReleaseUpdates atomic.Pointer[string]

// denyReleaseUpdates refuses an update of a release by the operator in the namespace
// deniedReleaseUpdates names, and admits every other request.
func denyReleaseUpdates(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "not an admission review", http.StatusBadRequest)
		return
	}
	ns := deniedReleaseUpdates.Load()
	deny := ns != nil && *ns == review.Request.Namespace && review.Request.UserInfo.Username == effectsOperator
	review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: !deny}
	if deny {
		review.Response.Result = &metav1.Status{Code: http.StatusForbidden, Message: "release update denied by the test"}
	}
	review.Request = nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

// noCleanup keeps what the first test serves past its end.
type noCleanup struct{ testing.TB }

func (noCleanup) Cleanup(func()) {}

func effectsFor(t *testing.T, fault faults) *effectsFixture {
	t.Helper()
	startBarrier(t)
	ctx := context.Background()
	envUID := randomUID(t)
	// An environment of its own, in a namespace the barrier maps to it.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "effects-", Labels: map[string]string{barrier.EnvironmentLabel: envUID}}}
	if fault.denyRoots {
		ns.Labels[denyRootsLabel] = "true"
	}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	snapshot := webSnapshot(t, ns.Name)
	if fault.snapshot != nil {
		snapshot = fault.snapshot(ns.Name)
	}
	release := &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "environment", Namespace: ns.Name},
		Spec: loopruntimev1.EnvironmentReleaseSpec{
			Identity: loopruntimev1.EnvironmentIdentity{
				TenantID: "tn-effects", ProjectID: "effects",
				EnvironmentUID: envUID,
			},
			Epoch: 1, Revision: 1, Snapshot: snapshot,
		},
	}
	if err := admin.Create(ctx, release); err != nil {
		t.Fatal(err)
	}
	authorized := []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}}
	if fault.runNamespace {
		run := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "effects-run-", Labels: map[string]string{barrier.EnvironmentLabel: envUID}}}
		if err := admin.Create(ctx, run); err != nil {
			t.Fatal(err)
		}
		authorized = append(authorized, loopruntimev1.AuthorizedNamespace{Name: run.Name, UID: string(run.UID), Role: loopruntimev1.NamespaceRoleRun})
	}
	registerEnvironment(t, release.Spec.Identity, authorized)
	var namespaces []string
	for _, a := range authorized {
		namespaces = append(namespaces, a.Name)
	}
	cfg := rest.CopyConfig(operatorBase)
	// Next to the wire, as a connection that drops a request or its answer does.
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if fault.refuse != nil {
				if err := fault.refuse(req); err != nil {
					return nil, err
				}
			}
			resp, err := rt.RoundTrip(req)
			if err == nil && fault.lose != nil && fault.lose(req) {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				return nil, errors.New("the answer was lost")
			}
			return resp, err
		})
	})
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
	// The operator keeps its records itself, through the same connection.
	writes := &barrier.Store{Client: c, Namespace: effectsPlatform, Exempt: barrier.ExemptNamespaces(effectsPlatform)}
	rs := &roots.Store{Writes: writes}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	recorder := events.NewFakeRecorder(100)
	return &effectsFixture{
		applier: &releaseapply.Applier{Client: c, Dynamic: dyn, Reader: admin, Writes: writes, Roots: rs, Generation: 1,
			Operator: effectsSubject, Events: recorder, Dependents: &barrier.Verifier{Client: c, Discovery: disco, Dynamic: dyn}},
		events: recorder, sink: sink, release: release, writes: writes, roots: rs, operator: c, namespaces: namespaces,
	}
}

// registerEnvironment writes the cell's registration of the environment of identity, which
// authorizes namespaces, as the tenant controller writes it.
func registerEnvironment(t *testing.T, identity loopruntimev1.EnvironmentIdentity, namespaces []loopruntimev1.AuthorizedNamespace) {
	t.Helper()
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Namespace: effectsPlatform, Name: namespaces[0].Name},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: identity, CellID: "cell-effects", Epoch: 1, Namespaces: namespaces,
			ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "tenant-standard"},
			Limits: loopruntimev1.EnvironmentLimits{MaxReplicas: 3, ContainerCPU: resource.MustParse("1"),
				ContainerMemory: resource.MustParse("1Gi"), ContainerEphemeralStorage: resource.MustParse("1Gi")},
		},
	}
	if err := admin.Create(context.Background(), reg); err != nil {
		t.Fatal(err)
	}
}

// pending returns the attempts the environment's record holds open.
func (f *effectsFixture) pending(t *testing.T) map[string]barrier.Attempt {
	t.Helper()
	r, err := f.writes.Get(context.Background(), releaseapply.Environment(f.release))
	if err != nil {
		t.Fatal(err)
	}
	return r.Pending
}

// isRecordWrite reports whether req writes the environment's barrier record.
func (f *effectsFixture) isRecordWrite(req *http.Request) bool {
	return req.Method != http.MethodGet && strings.HasSuffix(req.URL.Path, "/configmaps/"+barrier.Name(releaseapply.Environment(f.release)))
}

// isObjectWrite reports whether req writes the PodDisruptionBudget web-config.
func isObjectWrite(req *http.Request) bool {
	return req.Method != http.MethodGet && (strings.HasSuffix(req.URL.Path, "/poddisruptionbudgets/web-config") ||
		(req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/poddisruptionbudgets")))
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

// controllerOf returns the controller reference of the PodDisruptionBudget web-config.
func (f *effectsFixture) controllerOf(t *testing.T) *metav1.OwnerReference {
	t.Helper()
	cm := &policyv1.PodDisruptionBudget{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: "web-config"}, cm); err != nil {
		t.Fatal(err)
	}
	return metav1.GetControllerOf(cm)
}

// The root of a revision is created, and its UID is on the environment's record when the
// first write of an object hanging from it is sent; the object's controller is the root, by
// that UID, and no attempt is left open.
func TestRootIsOnRecordBeforeItsObjects(t *testing.T) {
	var f *effectsFixture
	var atFirstWrite *types.UID
	f = effectsFor(t, faults{refuse: func(req *http.Request) error {
		if isObjectWrite(req) && atFirstWrite == nil {
			uid := f.rootRecord(t, "web-r1").UID
			atFirstWrite = &uid
		}
		return nil
	}})
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	root := f.liveRoot(t, "web-r1")
	if atFirstWrite == nil || *atFirstWrite != root.UID {
		t.Fatalf("the record held UID %v for web-r1 when web-config was first written, want the root's %s", atFirstWrite, root.UID)
	}
	if ref := f.controllerOf(t); ref == nil || ref.UID != root.UID || ref.Kind != "OwnershipRoot" {
		t.Fatalf("web-config is controlled by %+v, want root web-r1 with UID %s", ref, root.UID)
	}
	if p := f.pending(t); len(p) != 0 {
		t.Fatalf("attempts left open: %+v", p)
	}
}

// A pass whose root's UID cannot reach the record sends no write of an object that would
// hang from the root: whether the record refuses the resolution of the root's CREATE and the
// UID with it, or only the write of the UID.
func TestNoObjectIsSentBeforeItsRootIsOnRecord(t *testing.T) {
	for name, from := range map[string]int32{"every record write after the root's CREATE": 1, "the write of the root's UID": 2} {
		t.Run(name, func(t *testing.T) {
			var f *effectsFixture
			var created atomic.Bool
			var writes atomic.Int32
			f = effectsFor(t, faults{refuse: func(req *http.Request) error {
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots") {
					created.Store(true)
				}
				if created.Load() && f.isRecordWrite(req) && writes.Add(1) >= from {
					return errors.New("the record cannot be written")
				}
				return nil
			}})
			if err := f.apply(t); err == nil {
				t.Fatal("a pass whose root's UID never reached the record succeeded, want its error")
			}
			if n := f.objectWrites(); n != 0 {
				t.Fatalf("an object was written before its root was on record: %+v", f.sink.all())
			}
		})
	}
}

// A root whose CREATE was stored while its UID never reached the record is adopted by its UID:
// the next pass ends the CREATE's attempt on a read of the root, puts the UID on record before
// any object hangs from it, and creates no second root. Its answer may be lost, or the answer
// of the record's write that resolves its attempt (#1465).
func TestRootStoredWithoutItsUIDIsAdopted(t *testing.T) {
	for name, lost := range map[string]func(f *effectsFixture, req *http.Request, created *atomic.Bool) bool{
		"the answer of the root's CREATE": func(_ *effectsFixture, req *http.Request, created *atomic.Bool) bool {
			return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots") && created.CompareAndSwap(false, true)
		},
		"the answer of the resolution of the root's CREATE": func(f *effectsFixture, req *http.Request, created *atomic.Bool) bool {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots") {
				created.Store(true)
				return false
			}
			return f.isRecordWrite(req) && created.CompareAndSwap(true, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var f *effectsFixture
			var created, watching atomic.Bool
			// The attempts the record holds open when the next pass sends its first write in
			// the namespace, or -1 before it does.
			var openAtFirstWrite atomic.Int64
			openAtFirstWrite.Store(-1)
			f = effectsFor(t, faults{
				lose: func(req *http.Request) bool { return lost(f, req, &created) },
				refuse: func(req *http.Request) error {
					if watching.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/namespaces/"+f.release.Namespace+"/") && openAtFirstWrite.Load() == -1 {
						r, err := f.writes.Get(context.Background(), releaseapply.Environment(f.release))
						if err != nil {
							return err
						}
						openAtFirstWrite.Store(int64(len(r.Pending)))
					}
					return nil
				},
			})
			if err := f.apply(t); err == nil {
				t.Fatal("the pass that lost an answer succeeded, want its error")
			}
			stored := f.liveRoot(t, "web-r1")
			before := len(f.sink.all())
			watching.Store(true)
			err := f.apply(t)
			watching.Store(false)
			if n := openAtFirstWrite.Load(); n != 0 {
				t.Fatalf("the next pass wrote in the namespace with %d attempts left open by the pass before", n)
			}
			for _, e := range f.sink.all()[before:] {
				if e.Resource.Resource == "ownershiproots" {
					t.Fatalf("the next pass wrote the root again: %+v", e)
				}
			}
			if err != nil {
				t.Fatalf("the next pass over a root stored without its UID: %v", err)
			}
			if got := f.rootRecord(t, "web-r1").UID; got != stored.UID {
				t.Fatalf("the record holds UID %q, want the stored root's %s", got, stored.UID)
			}
			if ref := f.controllerOf(t); ref == nil || ref.UID != stored.UID {
				t.Fatalf("web-config is controlled by %+v, want the stored root %s", ref, stored.UID)
			}
			if p := f.pending(t); len(p) != 0 {
				t.Fatalf("attempts left open: %+v", p)
			}
		})
	}
}

// A root stored under the name of one of the revision's roots for another release is not
// adopted, even with the revision's content: the revision stalls and nothing hangs from it.
func TestRootOfAnotherReleaseIsNotAdopted(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	foreign := &loopruntimev1.OwnershipRoot{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "web-r1"},
		Spec: loopruntimev1.OwnershipRootSpec{ReleaseUID: "44444444-4444-4444-4444-444444444444", Component: "web",
			Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("a", 64), Revision: 1},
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
	if err := admin.Get(ctx, client.ObjectKey{Namespace: f.release.Namespace, Name: "web-config"}, &policyv1.PodDisruptionBudget{}); !apierrors.IsNotFound(err) {
		t.Fatalf("web-config read %v, want it never created", err)
	}
}

// foreignObject creates web-config with the environment's labels and owner, or none.
func foreignObject(t *testing.T, f *effectsFixture, owner *metav1.OwnerReference) *policyv1.PodDisruptionBudget {
	t.Helper()
	cm := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "web-config", Labels: map[string]string{
			celldelivery.TenantIDLabel:       f.release.Spec.Identity.TenantID,
			celldelivery.ProjectIDLabel:      f.release.Spec.Identity.ProjectID,
			celldelivery.EnvironmentUIDLabel: f.release.Spec.Identity.EnvironmentUID,
		}},
		Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "foreign"}}},
	}
	if owner != nil {
		yes := true
		owner.Controller = &yes
		cm.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	if err := admin.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

// objectWrites counts the effects on web-config.
func (f *effectsFixture) objectWrites() int {
	n := 0
	for _, e := range f.sink.all() {
		if e.Resource.Resource == "poddisruptionbudgets" && e.Name == "web-config" {
			n++
		}
	}
	return n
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
			f := effectsFor(t, faults{})
			cm := foreignObject(t, f, owner)
			if err := f.apply(t); err != nil {
				t.Fatal(err)
			}
			stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
			if n := f.objectWrites(); n != 0 {
				t.Fatalf("the operator wrote an object it does not own %d times: %+v", n, f.sink.all())
			}
			live := &policyv1.PodDisruptionBudget{}
			if err := admin.Get(context.Background(), client.ObjectKeyFromObject(cm), live); err != nil {
				t.Fatal(err)
			}
			if live.Spec.Selector.MatchLabels["a"] != "foreign" || live.ResourceVersion != cm.ResourceVersion {
				t.Fatalf("web-config %v at %s, want it untouched at %s", live.Spec.Selector, live.ResourceVersion, cm.ResourceVersion)
			}
		})
	}
}

// A generation the effects stalled has no further effect, even once what stalled it is gone:
// it waits for a new spec.
func TestAStalledGenerationHasNoFurtherEffect(t *testing.T) {
	f := effectsFor(t, faults{})
	cm := foreignObject(t, f, nil)
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
	if err := admin.Delete(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	before := len(f.sink.all())
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	if after := f.sink.all()[before:]; len(after) != 0 {
		t.Fatalf("a stalled generation wrote %+v", after)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
}

// A field another manager owns stalls the revision with that reason: a new read does not end
// the conflict, so the effects do not retry it.
func TestAFieldAnotherManagerOwnsStallsTheRevision(t *testing.T) {
	f := effectsFor(t, faults{})
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	theirs := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
		"metadata": map[string]any{"namespace": f.release.Namespace, "name": "web-config"},
		"spec":     map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"a": "theirs"}}}}}
	if err := admin.Apply(context.Background(), client.ApplyConfigurationFromUnstructured(theirs), client.FieldOwner("another-manager"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	stalledWith(t, f, releaseapply.ReasonFieldOwned)
}

// A CREATE of an object refused because another object took its name is ended only by its
// answer: when the write's own resolution on it fails, the pass resolves the attempt from the
// answer the write returned, and no attempt is left open.
func TestARefusedCreateWhoseResolutionFailedIsResolved(t *testing.T) {
	var f *effectsFixture
	var raced, failOnce atomic.Bool
	f = effectsFor(t, faults{refuse: func(req *http.Request) error {
		if req.Method == http.MethodPost && isObjectWrite(req) && raced.CompareAndSwap(false, true) {
			foreignObject(t, f, nil)
			failOnce.Store(true)
			return nil
		}
		if f.isRecordWrite(req) && failOnce.CompareAndSwap(true, false) {
			return errors.New("the record cannot be written")
		}
		return nil
	}})
	if _, err := f.applier.Apply(context.Background(), read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})); err != nil {
		t.Fatalf("the pass whose CREATE lost the race: %v", err)
	}
	if !raced.Load() {
		t.Fatal("the pass sent no CREATE of web-config: the fixture raced nothing")
	}
	if p := f.pending(t); len(p) != 0 {
		t.Fatalf("attempts left open: %+v", p)
	}
}

// An attempt with no evidence of its end keeps the next pass from writing: a root's CREATE
// admitted by the barrier and refused after it, whose answer is lost, may still be stored for
// all a read can tell, and a second CREATE could take its name.
func TestAnUnansweredRootCreateIsNotSentAgain(t *testing.T) {
	var f *effectsFixture
	f = effectsFor(t, faults{denyRoots: true, lose: func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/ownershiproots")
	}})
	if err := f.apply(t); err == nil {
		t.Fatal("the pass whose root CREATE lost its answer succeeded, want its error")
	}
	if p := f.pending(t); len(p) != 1 {
		t.Fatalf("pending %+v after the unanswered CREATE, want its attempt: the fixture lost nothing", p)
	}
	res, err := f.applier.Apply(context.Background(), read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}))
	if err != nil {
		t.Fatalf("the next pass: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("the next pass while an attempt is open: %+v; want a requeue to look for its evidence again", res)
	}
	creates := 0
	for _, e := range f.sink.all() {
		if e.Resource.Resource == "ownershiproots" && e.Verb == releaseapply.VerbCreate {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("the root's CREATE was sent %d times, want once while its first attempt is open: %+v", creates, f.sink.all())
	}
	// The wait is said on the release, naming the attempt and what it lacks (#1246).
	var id string
	for k := range f.pending(t) {
		id = k
	}
	select {
	case e := <-f.events.Events:
		if !strings.Contains(e, releaseapply.ReasonAttemptPending) || !strings.Contains(e, id) || !strings.Contains(e, "ownershiproots") {
			t.Fatalf("the event of the wait is %q, want %s naming attempt %s and its resource", e, releaseapply.ReasonAttemptPending, id)
		}
	default:
		t.Fatalf("the pass that waits for attempt %s reported nothing on the release", id)
	}
}

// An object controlled by another root of the environment is not taken over: it belongs to
// another unit, which a revision being prepared never changes.
func TestObjectOfAnotherRootOfTheEnvironmentIsNotWritten(t *testing.T) {
	var f *effectsFixture
	var raced atomic.Bool
	var api types.UID
	f = effectsFor(t, faults{
		snapshot: func(ns string) []byte { return snapshotOf(t, []string{"api", "web"}, map[string]any{"a": "1"}, ns) },
		refuse: func(req *http.Request) error {
			if req.Method == http.MethodPost && isObjectWrite(req) && raced.CompareAndSwap(false, true) {
				api = f.rootRecord(t, "api-r1").UID
				foreignObject(t, f, &metav1.OwnerReference{APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot", Name: "api-r1", UID: api})
			}
			return nil
		},
	})
	if err := f.apply(t); err != nil {
		t.Fatalf("the pass that raced: %v", err)
	}
	if !raced.Load() || api == "" {
		t.Fatal("the pass sent no CREATE of web-config after root api-r1 was on record: the fixture raced nothing")
	}
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
	if ref := f.controllerOf(t); ref == nil || ref.UID != api {
		t.Fatalf("web-config is controlled by %+v, want root api-r1 (%s) still", ref, api)
	}
}

// An object the API server refuses as invalid stalls the revision: a new read does not make
// it valid.
func TestAnObjectTheAPIServerRefusesStallsTheRevision(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte {
		return snapshotOf(t, []string{"web"}, map[string]any{"not a key!": "1"}, ns)
	}})
	if err := f.apply(t); err != nil {
		t.Fatal(err)
	}
	stalledWith(t, f, releaseapply.ReasonObjectInvalid)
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

// A confirmed revision is applied again on every later pass (a resync, a restart, a status
// change) from the roots the record holds for it: it is not prepared again, and no root is
// created.
func TestAConfirmedRevisionIsAppliedAgain(t *testing.T) {
	f := effectsFor(t, faults{})
	if err := f.apply(t); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, f.release.Spec.Revision); err != nil {
		t.Fatalf("confirm revision %d: %v", f.release.Spec.Revision, err)
	}
	before := len(f.sink.all())
	if err := f.apply(t); err != nil {
		t.Fatalf("the pass after the confirmation: %v", err)
	}
	for _, e := range f.sink.all()[before:] {
		if e.Resource.Resource == "ownershiproots" && e.Verb == releaseapply.VerbCreate {
			t.Fatalf("the pass after the confirmation created a root: %+v", e)
		}
	}
	if c := f.controllerOf(t); c == nil || c.UID != f.rootRecord(t, "web-r1").UID {
		t.Fatalf("web-config controller %+v, want the confirmed root web-r1", c)
	}
}

// The reconciler puts its finalizer on a release in the environment's namespace through the
// barrier's fence, as the operator's user: the write that comes before any effect of a
// revision is one the fence lets through.
func TestTheReconcilerPutsItsFinalizerThroughTheBarrier(t *testing.T) {
	f := effectsFor(t, faults{})
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatalf("the reconciler's first pass, as the operator through the barrier: %v", err)
	}
	if got := read(t, key).Finalizers; !slices.Contains(got, loopruntimev1.EnvironmentReleaseFinalizer) {
		t.Fatalf("finalizers %v, want %s", got, loopruntimev1.EnvironmentReleaseFinalizer)
	}
}

// The fence lets through the reconciler's finalizer alone: any other write of the operator to
// a release without an attempt that adds something is refused, a label added with the
// finalizer, another finalizer, an annotation. (An update that only removes finalizers passes
// the handler by design, releasesOnly, for every object.)
func TestOtherReleaseWritesOfTheOperatorAreFenced(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	fenced := func(what string, change func(*loopruntimev1.EnvironmentRelease)) {
		t.Helper()
		release := read(t, key)
		patch := client.MergeFrom(release.DeepCopy())
		change(release)
		err := f.operator.Patch(ctx, release, patch, client.FieldOwner(releaseapply.FieldManagerFinalizer))
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) || !strings.Contains(err.Error(), "field manager") {
			t.Errorf("the operator's %s without an attempt: %v; want the fence to refuse it", what, err)
		}
	}
	fenced("finalizer added with a label", func(r *loopruntimev1.EnvironmentRelease) {
		r.Finalizers = append(r.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer)
		r.Labels = map[string]string{"effects.test/added": "with-the-finalizer"}
	})
	fenced("finalizer added with another one", func(r *loopruntimev1.EnvironmentRelease) {
		r.Finalizers = append(r.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer, "effects.test/other")
	})
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatalf("the reconciler's finalizer: %v", err)
	}
	if got := read(t, key).Finalizers; !slices.Contains(got, loopruntimev1.EnvironmentReleaseFinalizer) {
		t.Fatalf("finalizers %v after the reconciler's pass, want %s", got, loopruntimev1.EnvironmentReleaseFinalizer)
	}
	fenced("annotation", func(r *loopruntimev1.EnvironmentRelease) {
		r.Annotations = map[string]string{"effects.test/added": "alone"}
	})
}
