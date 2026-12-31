// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package envdeletion_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
	"github.com/getloopscale/loop-runtime/operators/internal/webhooktest"
)

// The tests run against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs), with the barrier's webhooks
// and its cleanup webhooks served by the test process and registered as a cell registers
// them. No controller runs: a deleted namespace stays Terminating, and the tests play the
// namespace controller where they need it (collect).

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "envdeletion-operator"
)

var (
	scheme      = runtime.NewScheme()
	admin       client.Client
	operatorCfg *rest.Config
	// requests are the mutating requests the operator sent, as "METHOD path", in order.
	requests requestLog
	// holds keeps the operator's first write of a name waiting at admission (holdWrite).
	holds sync.Map
)

type requestLog struct {
	mu  sync.Mutex
	all []string
}

func (l *requestLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, s)
}

// since returns the requests logged after mark, which mark returned.
func (l *requestLog) since(mark int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.all[mark:])
}

func (l *requestLog) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.all)
}

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 0, errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		return 0, err
	}
	crd, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_environmentreleases.yaml"))
	if err != nil {
		return 0, err
	}
	mutated, err := mutationtest.MutatedFiles()
	if err != nil {
		return 0, err
	}
	if m, ok := mutated[crd]; ok {
		crd = m
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{crd}, ErrorIfCRDPathMissing: true}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	user, err := env.AddUser(envtest.User{Name: operatorName, Groups: []string{"system:masters"}}, cfg)
	if err != nil {
		return 0, err
	}
	operatorCfg = rest.CopyConfig(user.Config())
	operatorCfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet {
				requests.add(req.Method + " " + req.URL.Path)
			}
			return rt.RoundTrip(req)
		})
	})
	barrier.SendAuditIDs(operatorCfg)
	if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// noCleanup keeps what the first test serves past its end: the API server calls the
// webhooks in every test.
type noCleanup struct{ testing.TB }

func (noCleanup) Cleanup(func()) {}

var (
	barrierOnce sync.Once
	barrierErr  error
)

// startBarrier serves the barrier once for the whole process.
func startBarrier(t *testing.T) {
	t.Helper()
	barrierOnce.Do(func() { barrierErr = serveBarrier(t) })
	if barrierErr != nil {
		t.Fatal(barrierErr)
	}
}

// serveBarrier serves the barrier and a holding webhook, registers them for the operator's
// writes, and waits until the barrier refuses an operator write that names no attempt.
func serveBarrier(t *testing.T) error {
	ctx := context.Background()
	exempt := barrier.ExemptNamespaces(platformNamespace)
	handler, err := barrier.Handler(barrier.WebhookConfig{
		Writer:     operatorName,
		Record:     &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: exempt},
		Namespaces: admin,
		Evidence:   &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: exempt},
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
	cleanup, err := barrier.CleanupAdmission{
		Operator:   operatorName,
		Record:     &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: exempt},
		Namespaces: admin,
	}.Handler()
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/barrier", handler)
	mux.Handle("/cleanup", cleanup)
	mux.HandleFunc("/hold", serveHold)
	srv := webhooktest.Serve(noCleanup{t}, mux)
	barrierURL, cleanupURL, holdURL := srv.Base+"/barrier", srv.Base+"/cleanup", srv.Base+"/hold"
	hooks := barrier.Webhooks(admissionregistrationv1.WebhookClientConfig{URL: &barrierURL, CABundle: srv.CA}, []string{operatorName}, platformNamespace)
	// The cell registers the cleanup webhooks with the barrier's (barrierserver): the operator's
	// DELETE of a namespace goes through them, as it does in a cell.
	hooks = append(hooks, barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &cleanupURL, CABundle: srv.CA}, operatorName, exempt)...)
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(15)
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold.envdeletion.test", ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &holdURL, CABundle: srv.CA},
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: barrier.EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	if err := admin.Create(ctx, &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "envdeletion-barrier"}, Webhooks: hooks,
	}); err != nil {
		return err
	}
	probe := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "envdeletion-probe", Labels: map[string]string{barrier.EnvironmentLabel: "probe"}}}
	if err := admin.Create(ctx, probe); err != nil {
		return err
	}
	operator, err := client.New(operatorCfg, client.Options{Scheme: scheme})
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

type held struct {
	reached, release chan struct{}
	once             sync.Once
}

// holdWrite keeps the next CREATE of a ConfigMap called name waiting at admission, after the
// barrier saw it, until release is called. reached is closed once the API server called the
// holding webhook for it.
func holdWrite(t *testing.T, name string) (reached <-chan struct{}, release func()) {
	t.Helper()
	h := &held{reached: make(chan struct{}), release: make(chan struct{})}
	holds.Store(name, h)
	var once sync.Once
	release = func() { once.Do(func() { close(h.release) }) }
	t.Cleanup(release)
	return h.reached, release
}

func serveHold(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "not an admission review", http.StatusBadRequest)
		return
	}
	allowed := true
	if v, ok := holds.LoadAndDelete(review.Request.Name); ok {
		h := v.(*held)
		close(h.reached)
		select {
		case <-h.release:
		case <-time.After(12 * time.Second):
			// A test that never releases its hold would see the write go through on its own.
			allowed = false
		}
	}
	out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: allowed}}
	if !allowed {
		out.Response.Result = &metav1.Status{Code: http.StatusForbidden, Message: "the test never released its hold"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// fixture is one environment of the cell: its two namespaces, held, with a ConfigMap the
// operator wrote and a release with the operator's finalizer, and the operator's deleter.
type fixture struct {
	environment string
	app, run    *corev1.Namespace
	release     *loopruntimev1.EnvironmentRelease
	deleter     *envdeletion.Deleter
	writer      *barrier.Writer
	writes      *barrier.Store
}

type fixtureOptions struct {
	// unheld names the namespace roles left without a hold.
	unheld []loopruntimev1.NamespaceRole
}

func newFixture(t *testing.T, opts fixtureOptions) *fixture {
	t.Helper()
	startBarrier(t)
	ctx := context.Background()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(b)
	env := uuidOf(b)
	f := &fixture{environment: env}
	for _, ns := range []**corev1.Namespace{&f.app, &f.run} {
		suffix := "app"
		if ns == &f.run {
			suffix = "run"
		}
		*ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "d-" + id + "-" + suffix, Labels: map[string]string{barrier.EnvironmentLabel: env}}}
		if err := admin.Create(ctx, *ns); err != nil {
			t.Fatal(err)
		}
	}
	operator, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	f.writes = &barrier.Store{Client: operator, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
	if err := f.writes.Open(ctx, env, 1, f.app.Name, f.run.Name); err != nil {
		t.Fatal(err)
	}
	f.writer = &barrier.Writer{Client: operator, Dynamic: dyn, Record: f.writes, Environment: env, Generation: 1}
	for role, ns := range map[loopruntimev1.NamespaceRole]*corev1.Namespace{loopruntimev1.NamespaceRoleApp: f.app, loopruntimev1.NamespaceRoleRun: f.run} {
		if slices.Contains(opts.unheld, role) {
			continue
		}
		if err := f.writer.Hold(ctx, ns.Name, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorName}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.writer.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: f.app.Name, Name: "web-config"}}); err != nil {
		t.Fatal(err)
	}
	// The release, as the delivery agent writes it and the reconciler adds its finalizer.
	f.release = &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "environment", Namespace: f.app.Name, Finalizers: []string{loopruntimev1.EnvironmentReleaseFinalizer}},
		Spec: loopruntimev1.EnvironmentReleaseSpec{
			Identity: loopruntimev1.EnvironmentIdentity{TenantID: "tn-envdeletion", ProjectID: "envdeletion", EnvironmentUID: env},
			Epoch:    1, Revision: 1, Snapshot: []byte(`{}`),
		},
	}
	if err := admin.Create(ctx, f.release); err != nil {
		t.Fatal(err)
	}
	f.deleter = &envdeletion.Deleter{
		Client: operator, Dynamic: dyn, Writes: f.writes,
		Verifier: &barrier.Verifier{Client: operator, Discovery: disc, Dynamic: dyn},
	}
	return f
}

// uuidOf makes an environment UID of the fixture's random bytes.
func uuidOf(b []byte) string {
	h := hex.EncodeToString(b)
	return "00000000-0000-4000-8000-" + h
}

// namespaces is what the environment's registration authorizes: each namespace pinned to
// the UID it has, the execution namespace first, so a step that deletes in the order given
// deletes it first.
func (f *fixture) namespaces() []loopruntimev1.AuthorizedNamespace {
	return []loopruntimev1.AuthorizedNamespace{
		{Name: f.run.Name, UID: string(f.run.UID), Role: loopruntimev1.NamespaceRoleRun},
		{Name: f.app.Name, UID: string(f.app.UID), Role: loopruntimev1.NamespaceRoleApp},
	}
}

func (f *fixture) step(t *testing.T, namespaces []loopruntimev1.AuthorizedNamespace) envdeletion.Outcome {
	t.Helper()
	out, err := f.deleter.Step(context.Background(), f.environment, namespaces)
	if err != nil {
		t.Fatalf("step of the deletion of %s: %v", f.environment, err)
	}
	return out
}

func (f *fixture) record(t *testing.T) barrier.Record {
	t.Helper()
	r, err := f.writes.Get(context.Background(), f.environment)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// awaitPending waits until the record holds an attempt on an object called name.
func (f *fixture) awaitPending(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, a := range f.record(t).Pending {
			if a.Name == name {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the barrier never put the write of %s on record", name)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// deleting reports whether a DELETE of the namespace was accepted.
func deleting(t *testing.T, ns *corev1.Namespace) bool {
	t.Helper()
	live := &corev1.Namespace{}
	if err := admin.Get(context.Background(), client.ObjectKey{Name: ns.Name}, live); err != nil {
		t.Fatal(err)
	}
	return live.DeletionTimestamp != nil
}

// collect plays the namespace controller for a terminating namespace: it deletes what the
// namespace holds, the releases and the hold among it. A finalizer keeps what it deletes
// until its owner removes it.
func collect(t *testing.T, ns *corev1.Namespace) {
	t.Helper()
	ctx := context.Background()
	if !deleting(t, ns) {
		t.Fatalf("namespace %s is not being deleted", ns.Name)
	}
	if err := admin.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteAllOf(ctx, &loopruntimev1.EnvironmentRelease{}, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: barrier.HoldName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// left lists what a namespace still holds of the kinds the fixture writes.
func left(t *testing.T, ns *corev1.Namespace) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	cms := &corev1.ConfigMapList{}
	if err := admin.List(ctx, cms, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	for _, o := range cms.Items {
		out = append(out, "configmap/"+o.Name)
	}
	rels := &loopruntimev1.EnvironmentReleaseList{}
	if err := admin.List(ctx, rels, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	for _, o := range rels.Items {
		out = append(out, "environmentrelease/"+o.Name)
	}
	rbs := &rbacv1.RoleBindingList{}
	if err := admin.List(ctx, rbs, client.InNamespace(ns.Name)); err != nil {
		t.Fatal(err)
	}
	for _, o := range rbs.Items {
		out = append(out, "rolebinding/"+o.Name)
	}
	return out
}

func (f *fixture) liveRelease(t *testing.T) (*loopruntimev1.EnvironmentRelease, bool) {
	t.Helper()
	r := &loopruntimev1.EnvironmentRelease{}
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: f.release.Name}, r)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

// deletes returns the DELETE requests among reqs, by path.
func deletes(reqs []string) []string {
	var out []string
	for _, r := range reqs {
		if p, ok := strings.CutPrefix(r, http.MethodDelete+" "); ok {
			out = append(out, p)
		}
	}
	return out
}
