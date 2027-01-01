// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// The reconciler tests run against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs), with the EnvironmentRelease
// CRD the chart installs. No manager runs: each test calls Reconcile itself, one step at a
// time, and reads back what the API server holds. The API server starts with the first test
// that needs it, so the tests of the state machine alone need none.

var (
	scheme  = runtime.NewScheme()
	admin   client.Client
	startup error
	once    sync.Once
	stop    func() error
	// testEnv and adminConfig add users; auditPath is the API server's audit log, every
	// request with its request object, written before the answer.
	testEnv     *envtest.Environment
	adminConfig *rest.Config
	auditPath   string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if stop != nil {
		if err := stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stop envtest:", err)
		}
	}
	os.Exit(code)
}

// cluster starts the API server once and fails the test when it cannot.
func cluster(t *testing.T) {
	t.Helper()
	once.Do(func() { startup = start() })
	if startup != nil {
		t.Fatal(startup)
	}
}

func start() error {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		return err
	}
	crd, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_environmentreleases.yaml"))
	if err != nil {
		return err
	}
	// A mutant of the CRD's validation reaches the API server through its mutated copy.
	mutated, err := mutationtest.MutatedFiles()
	if err != nil {
		return err
	}
	if m, ok := mutated[crd]; ok {
		crd = m
	}
	roots, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_ownershiproots.yaml"))
	if err != nil {
		return err
	}
	// The IngressRoutes and Middlewares of a server's routes, as the cell's Traefik declares them.
	ingressRoutes, err := filepath.Abs(filepath.Join("..", "..", "..", "infra", "helm", "traefik-crds", "files", "traefik.io_ingressroutes.yaml"))
	if err != nil {
		return err
	}
	middlewares, err := filepath.Abs(filepath.Join("..", "..", "..", "infra", "helm", "traefik-crds", "files", "traefik.io_middlewares.yaml"))
	if err != nil {
		return err
	}
	interceptorRoutes, err := filepath.Abs(filepath.Join("..", "..", "..", "infra", "helm", "keda-http-addon-crds", "files", "http.keda.sh_interceptorroutes.yaml"))
	if err != nil {
		return err
	}
	registrations, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_environmentregistrations.yaml"))
	if err != nil {
		return err
	}
	// The confirmed copy each revision keeps before its first object.
	snapshots, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_releasesnapshots.yaml"))
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "releaseapply-audit-")
	if err != nil {
		return err
	}
	policy := filepath.Join(dir, "audit-policy.yaml")
	auditPath = filepath.Join(dir, "audit.log")
	if err := os.WriteFile(policy, []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Request\n"), 0o600); err != nil {
		return err
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{crd, roots, snapshots, ingressRoutes, middlewares, interceptorRoutes, registrations},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{scaledObjectCRD(), certificateCRD()},
		ErrorIfCRDPathMissing: true,
	}
	env.ControlPlane.GetAPIServer().Configure().
		Set("audit-policy-file", policy).
		Set("audit-log-path", auditPath).
		Set("audit-log-mode", "blocking").
		Set("audit-log-maxsize", "102400")
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return fmt.Errorf("start envtest: %w", err)
	}
	testEnv, adminConfig = env, cfg
	stop = func() error { return errors.Join(env.Stop(), os.RemoveAll(dir)) }
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	return nil
}

const digestPattern = "0123456789abcdef"

func newRelease(t *testing.T, epoch, revision int64, snapshot string) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	cluster(t)
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "release-"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	r := &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "environment", Namespace: ns.Name},
		Spec: loopruntimev1.EnvironmentReleaseSpec{
			Identity: loopruntimev1.EnvironmentIdentity{
				TenantID: "tn-apply", ProjectID: "proj-apply",
				EnvironmentUID: "33333333-3333-3333-3333-333333333333",
			},
			Epoch: epoch, Revision: revision, Snapshot: []byte(snapshot),
		},
	}
	if err := admin.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func read(t *testing.T, key types.NamespacedName) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r := &loopruntimev1.EnvironmentRelease{}
	if err := admin.Get(context.Background(), key, r); err != nil {
		t.Fatal(err)
	}
	return r
}

// recorder is the effects of a revision: it records each call with what the API server held
// for the release at that moment.
type recorder struct {
	mu    sync.Mutex
	calls []*loopruntimev1.EnvironmentRelease
}

func (e *recorder) Apply(ctx context.Context, r *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	held := &loopruntimev1.EnvironmentRelease{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(r), held); err != nil {
		return reconcile.Result{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, held)
	return reconcile.Result{}, nil
}

func (e *recorder) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

// applyOnly is the effects of a test that writes the status directly.
type applyOnly interface {
	Apply(ctx context.Context, r *loopruntimev1.EnvironmentRelease) (reconcile.Result, error)
}

// directStatus is effects whose status writes c sends directly (RecordStatus), as a test
// without the barrier writes them; the barrier's own tests use Applier.RecordStatus.
type directStatus struct {
	applyOnly
	c client.Client
}

func (d directStatus) Settle(context.Context, *loopruntimev1.EnvironmentRelease) (reconcile.Result, bool, error) {
	return reconcile.Result{}, false, nil
}

func (d directStatus) RecoverStatus(context.Context, *loopruntimev1.EnvironmentRelease) error {
	return nil
}

func (d directStatus) RecordStatus(ctx context.Context, r *loopruntimev1.EnvironmentRelease, st loopruntimev1.EnvironmentReleaseStatus) error {
	return releaseapply.RecordStatus(ctx, d.c, r, st)
}

func reconciler(t *testing.T, c client.Client, reader client.Reader, effects applyOnly) *releaseapply.Reconciler {
	t.Helper()
	var e releaseapply.Effects
	if full, ok := effects.(releaseapply.Effects); ok {
		e = full
	} else {
		e = directStatus{applyOnly: effects, c: c}
	}
	r, err := releaseapply.New(releaseapply.Reconciler{Client: c, Reader: reader, Effects: e, Events: events.NewFakeRecorder(100)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func step(t *testing.T, r *releaseapply.Reconciler, key types.NamespacedName) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	return err
}

func TestEffectsStartOnlyAfterFinalizerAndIntentArePersisted(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	rec := reconciler(t, admin, admin, effects)

	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	held := read(t, key)
	if !slices.Contains(held.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) || held.Status.Intent != nil || effects.count() != 0 {
		t.Fatalf("after step 1: finalizers %v, intent %+v, effects %d; want the finalizer alone", held.Finalizers, held.Status.Intent, effects.count())
	}
	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	held = read(t, key)
	if held.Status.Intent == nil || held.Status.Intent.Revision != 1 || effects.count() != 0 {
		t.Fatalf("after step 2: intent %+v, effects %d; want the intent of revision 1 and no effect", held.Status.Intent, effects.count())
	}
	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	if effects.count() != 1 {
		t.Fatalf("after step 3: %d effects, want 1", effects.count())
	}
	seen := effects.calls[0]
	want, err := releaseapply.IntentOf(seen)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(seen.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) || seen.Status.Intent == nil || *seen.Status.Intent != want {
		t.Fatalf("effects started while the API server held finalizers %v and intent %+v; want the finalizer and intent %+v", seen.Finalizers, seen.Status.Intent, want)
	}
}

// failingStatus refuses every status write, as a crash between the finalizer and the intent
// would leave it.
type failingStatus struct{ client.Client }

func (c failingStatus) Status() client.SubResourceWriter { return failingWriter{} }

type failingWriter struct{ client.SubResourceWriter }

func (failingWriter) Apply(context.Context, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
	return errors.New("the operator stopped before its status write")
}

func TestStopBetweenFinalizerAndIntentStartsNoEffect(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	crashing := reconciler(t, failingStatus{admin}, admin, effects)
	if err := step(t, crashing, key); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := step(t, crashing, key); err == nil {
			t.Fatal("the status write was refused, and the step reported no error")
		}
	}
	if effects.count() != 0 {
		t.Fatalf("%d effects started with no intent on record", effects.count())
	}
	if held := read(t, key); held.Status.Intent != nil {
		t.Fatalf("intent %+v recorded through a refused write", held.Status.Intent)
	}
	next := reconciler(t, admin, admin, effects)
	for range 2 {
		if err := step(t, next, key); err != nil {
			t.Fatal(err)
		}
	}
	if effects.count() != 1 {
		t.Fatalf("the next leader started %d effects, want 1", effects.count())
	}
}

// staleReader returns a copy of the release taken before the test changed it.
type staleReader struct {
	client.Reader
	stale *loopruntimev1.EnvironmentRelease
}

func (s staleReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	s.stale.DeepCopyInto(obj.(*loopruntimev1.EnvironmentRelease))
	return nil
}

func TestIntentOfAStaleReadIsRefused(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	if err := step(t, reconciler(t, admin, admin, effects), key); err != nil {
		t.Fatal(err)
	}
	stale := read(t, key)

	// The agent writes revision 2 after the operator's read of revision 1.
	newer := read(t, key)
	newer.Spec.Revision, newer.Spec.Snapshot = 2, []byte("snapshot-2")
	if err := admin.Update(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	err := step(t, reconciler(t, admin, staleReader{stale: stale}, effects), key)
	if !apierrors.IsConflict(errors.Unwrap(err)) {
		t.Fatalf("the intent of revision 1 over revision 2: %v, want a conflict", err)
	}
	if held := read(t, key); held.Status.Intent != nil || effects.count() != 0 {
		t.Fatalf("intent %+v, effects %d after a stale read; want neither", held.Status.Intent, effects.count())
	}
}

func TestNewRevisionIsIntendedBeforeItsEffects(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	rec := reconciler(t, admin, admin, effects)
	for range 3 {
		if err := step(t, rec, key); err != nil {
			t.Fatal(err)
		}
	}
	// The revision certified, as the effects would record it.
	held := read(t, key)
	held.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	releaseapply.Certify(held, &held.Status, []string{"web"}, "")
	if err := releaseapply.RecordStatus(context.Background(), admin, held, held.Status); err != nil {
		t.Fatal(err)
	}

	next := read(t, key)
	next.Spec.Revision, next.Spec.Snapshot = 2, []byte("snapshot-2")
	if err := admin.Update(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	res, err := rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	if err != nil || res.RequeueAfter != releaseapply.NextStep {
		t.Fatalf("revision 2's intent step: %+v, %v; want a requeue after %s", res, err, releaseapply.NextStep)
	}
	held = read(t, key)
	ready := meta.FindStatusCondition(held.Status.Conditions, loopruntimev1.TypeReady)
	if effects.count() != 1 || held.Status.Intent.Revision != 2 || len(held.Status.Components) != 0 ||
		ready == nil || ready.Status != metav1.ConditionFalse || ready.ObservedGeneration != held.Generation {
		t.Fatalf("after revision 2: effects %d, intent %+v, components %v, Ready %+v; want the intent of 2, Ready False for generation %d, no observation and no new effect",
			effects.count(), held.Status.Intent, held.Status.Components, ready, held.Generation)
	}
	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	if effects.count() != 2 || effects.calls[1].Status.Intent.Revision != 2 {
		t.Fatalf("effects %d; want revision 2's effects to start after its intent", effects.count())
	}
}

func TestDeletionKeepsTheFinalizerAndStartsNoEffect(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	rec := reconciler(t, admin, admin, effects)
	for range 2 {
		if err := step(t, rec, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.Delete(context.Background(), read(t, key)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := step(t, rec, key); err != nil {
			t.Fatal(err)
		}
	}
	held := read(t, key)
	if !slices.Contains(held.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) || held.Status.Phase != loopruntimev1.ReleaseDeleting || effects.count() != 0 {
		t.Fatalf("finalizers %v, phase %s, effects %d; want the finalizer kept, Deleting, and no effect", held.Finalizers, held.Status.Phase, effects.count())
	}
}

func TestStatusBoundsAreEnforcedByTheAPIServer(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	intent := loopruntimev1.ReleaseIntent{Epoch: 1, Revision: 1, Generation: 1, SnapshotDigest: strings.Repeat(digestPattern, 4)}
	cond := func(i int, message string) metav1.Condition {
		return metav1.Condition{Type: fmt.Sprintf("Type%d", i), Status: metav1.ConditionTrue, Reason: "Test", Message: message, LastTransitionTime: metav1.Now()}
	}
	component := func(i int) loopruntimev1.ComponentStatus {
		return loopruntimev1.ComponentStatus{Name: fmt.Sprintf("c%d", i), Role: "server-direct", Epoch: 1, Revision: 1, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*loopruntimev1.EnvironmentReleaseStatus)
		refused string
	}{
		{"21 conditions", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			for i := range loopruntimev1.MaxReleaseConditions + 1 {
				s.Conditions = append(s.Conditions, cond(i, "m"))
			}
		}, "status.conditions"},
		{"a condition message of 1025 characters", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			s.Conditions = []metav1.Condition{cond(0, strings.Repeat("x", loopruntimev1.MaxStatusMessageLength+1))}
		}, "at most 1024 bytes"},
		{"a condition message of 513 characters and 1026 bytes", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			s.Conditions = []metav1.Condition{cond(0, strings.Repeat("é", 513))}
		}, "at most 1024 bytes"},
		{"one condition of other writers past their bound", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			for i := range loopruntimev1.MaxForeignConditions + 1 {
				s.Conditions = append(s.Conditions, cond(i, "m"))
			}
		}, "at most 16 conditions"},
		{"65 components", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			for i := range loopruntimev1.MaxReleaseComponents + 1 {
				s.Components = append(s.Components, component(i))
			}
		}, "status.components"},
		{"a component message of 257 characters", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Message = strings.Repeat("x", loopruntimev1.MaxComponentMessageLength+1)
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "status.components[0].message"},
		{"a component message of 129 characters and 258 bytes", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Message = strings.Repeat("é", 129)
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "at most 256 bytes"},
		{"a diagnosis message of 129 characters and 258 bytes", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Diagnosis = &loopruntimev1.PodDiagnosis{Pod: "web-0", Reason: "CrashLoopBackOff", Message: strings.Repeat("é", 129)}
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "at most 256 bytes"},
		{"a component name JSON escapes", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Name = "web\x01"
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "status.components[0].name"},
		{"a component reason JSON escapes", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Reason = "Ready\x01"
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "status.components[0].reason"},
		{"an observation without its intent's epoch and generation", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			c := component(0)
			c.Epoch, c.Generation = 0, 0
			s.Components = []loopruntimev1.ComponentStatus{c}
		}, "status.components[0].epoch"},
		{"an observed revision past the intent", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			s.ObservedRevision = 2
		}, "observedRevision cannot pass the revision of the intent"},
		{"an intent digest that is not a SHA-256", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			s.Intent.SnapshotDigest = "abc"
		}, "status.intent.snapshotDigest"},
		{"an unknown phase", func(s *loopruntimev1.EnvironmentReleaseStatus) {
			s.Phase = "Ready"
		}, "status.phase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := read(t, key)
			held.Status = loopruntimev1.EnvironmentReleaseStatus{Intent: intent.DeepCopy(), ObservedRevision: 1}
			tc.mutate(&held.Status)
			err := admin.Status().Update(context.Background(), held)
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("write of %s: %v; want it refused as invalid, naming %q", tc.name, err, tc.refused)
			}
		})
	}
}

// The largest release the bounds allow fits in one etcd request: the largest spec the
// dispatcher sends (768 KiB serialized), annotations at the release admission policy's budget,
// and a status at every bound, with every annotation and message made of characters JSON
// escapes to six bytes.
func TestLargestReleaseWithinTheBoundsIsStored(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	const maxSpec, etcdRequest = 768 << 10, 3 << 19
	escaped := func(n int) string { return strings.Repeat("\x01", n) }
	held := read(t, key)
	held.Annotations = map[string]string{"example.com/padding": escaped(loopruntimev1.MaxReleaseMetadataBytes - len("example.com/padding") - metadataBytes(held.Labels))}
	held.Spec.Snapshot = nil
	spec, err := json.Marshal(held.Spec)
	if err != nil {
		t.Fatal(err)
	}
	// base64 makes four bytes of every three; the rest of the spec is already in spec.
	held.Spec.Snapshot = bytes.Repeat([]byte{0xff}, (maxSpec-len(spec)-2)/4*3)
	if spec, err = json.Marshal(held.Spec); err != nil || len(spec) > maxSpec || len(spec) < maxSpec-8 {
		t.Fatalf("the spec serializes to %d bytes (%v), want just under %d", len(spec), err, maxSpec)
	}
	if err := admin.Update(context.Background(), held); err != nil {
		t.Fatalf("the largest spec and annotations were refused: %v", err)
	}
	held = read(t, key)
	// The bound is the dispatcher's spec, above what a cell decodes (cellapi.MaxSnapshotBytes):
	// the intent is written by hand, as IntentOf refuses that snapshot.
	intent := loopruntimev1.ReleaseIntent{Epoch: held.Spec.Epoch, Revision: held.Spec.Revision, Generation: held.Generation,
		SnapshotDigest: releaseapply.SnapshotDigest(held.Spec.Snapshot)}
	held.Status = loopruntimev1.EnvironmentReleaseStatus{ObservedGeneration: held.Generation, ObservedRevision: 1, Intent: &intent,
		Phase: loopruntimev1.ReleaseCompensating, SchemaVersion: math.MaxInt64}
	for i := range loopruntimev1.MaxReleaseConditions {
		typ := fmt.Sprintf("example.com/%s%02d", strings.Repeat("T", 300), i)
		if i < len(releaseapply.OperatorConditions) {
			typ = releaseapply.OperatorConditions[i]
		}
		held.Status.Conditions = append(held.Status.Conditions, metav1.Condition{Type: typ, Status: metav1.ConditionUnknown,
			Reason: strings.Repeat("R", 1024), Message: escaped(loopruntimev1.MaxStatusMessageLength), ObservedGeneration: held.Generation,
			LastTransitionTime: metav1.Now()})
	}
	for i := range loopruntimev1.MaxReleaseComponents {
		held.Status.Components = append(held.Status.Components, loopruntimev1.ComponentStatus{
			Name: fmt.Sprintf("%s%02d", strings.Repeat("n", 61), i), Role: strings.Repeat("r", 63),
			Epoch: intent.Epoch, Revision: intent.Revision, Generation: intent.Generation, State: loopruntimev1.ComponentProgressing,
			Reason: strings.Repeat("R", 128), Message: escaped(loopruntimev1.MaxComponentMessageLength),
			Diagnosis: &loopruntimev1.PodDiagnosis{Pod: strings.Repeat("p", 253), Container: strings.Repeat("c", 63),
				Reason: strings.Repeat("R", 128), Message: escaped(loopruntimev1.MaxComponentMessageLength), RestartCount: 1 << 30},
		})
	}
	if err := admin.Status().Update(context.Background(), held); err != nil {
		t.Fatalf("the largest status within the bounds was refused: %v", err)
	}
	stored, err := json.Marshal(read(t, key))
	if err != nil || len(stored) >= etcdRequest {
		t.Fatalf("the largest release serializes to %d bytes (%v), want under the %d of one etcd request", len(stored), err, etcdRequest)
	}
	t.Logf("the largest release serializes to %d bytes, %d under the etcd request limit", len(stored), etcdRequest-len(stored))
}

// metadataBytes counts labels or annotations as the release admission policy does.
func metadataBytes(m map[string]string) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v)
	}
	return n
}

func TestStatusWriteKeepsWhatOtherWritersOwn(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	rec := reconciler(t, admin, admin, &recorder{})
	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	// Another writer owns one condition of the status, under its own field manager.
	held := read(t, key)
	// foreign is the other writer's apply of its condition, a fresh body each time: an apply
	// writes the API server's answer back into the object it sends.
	foreign := func(status ...string) *unstructured.Unstructured {
		conditions := []any{}
		for _, s := range status {
			conditions = append(conditions, map[string]any{
				"type": "Foreign", "status": s, "reason": "Test", "message": "", "lastTransitionTime": metav1.Now().UTC().Format("2006-01-02T15:04:05Z"),
			})
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
			"metadata": map[string]any{"name": held.Name, "namespace": held.Namespace},
			"status":   map[string]any{"conditions": conditions},
		}}
	}
	if err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(foreign("True")), client.FieldOwner("another-writer")); err != nil {
		t.Fatal(err)
	}
	if err := step(t, rec, key); err != nil {
		t.Fatal(err)
	}
	held = read(t, key)
	if held.Status.Intent == nil || meta.FindStatusCondition(held.Status.Conditions, "Foreign") == nil {
		t.Fatalf("intent %+v, conditions %+v; want the intent recorded and the other writer's condition kept", held.Status.Intent, held.Status.Conditions)
	}
	for _, e := range held.ManagedFields {
		if e.Manager == releaseapply.FieldManagerStatus && e.Operation != metav1.ManagedFieldsOperationApply {
			t.Fatalf("the operator's status manager wrote by %s, want apply only", e.Operation)
		}
		if e.Manager == releaseapply.FieldManagerStatus && e.FieldsV1 != nil && strings.Contains(string(e.FieldsV1.Raw), `\"type\":\"Foreign\"`) {
			t.Fatalf("the operator's status manager owns the other writer's condition: %s", e.FieldsV1.Raw)
		}
	}
	// The other writer still changes and then removes its condition without forcing.
	if err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(foreign("False")), client.FieldOwner("another-writer")); err != nil {
		t.Fatalf("the other writer changed its own condition: %v", err)
	}
	if err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(foreign()), client.FieldOwner("another-writer")); err != nil {
		t.Fatalf("the other writer removed its own condition: %v", err)
	}
	if held = read(t, key); meta.FindStatusCondition(held.Status.Conditions, "Foreign") != nil || held.Status.Intent == nil {
		t.Fatalf("conditions %+v, intent %+v; want the other writer's condition gone and the intent kept", held.Status.Conditions, held.Status.Intent)
	}
}
