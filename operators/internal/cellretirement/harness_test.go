// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellretirement_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/cellretirement"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/webhooktest"
)

// The tests run against a real API server and etcd (envtest), with the barrier's webhooks and
// its cleanup webhooks served by the test process and registered for the operator's writes,
// as a cell registers them. No controller runs: a deleted namespace stays Terminating, and the tests play the
// namespace controller where they need it (collect).

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "cellretirement-operator"
)

var (
	scheme      = runtime.NewScheme()
	admin       client.Client
	adminCfg    *rest.Config
	operatorCfg *rest.Config
	// deletes are the operator's DELETE requests, by path, in order.
	deletes requestLog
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

func (l *requestLog) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range l.all {
		if p == s {
			return true
		}
	}
	return false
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
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			return 0, err
		}
	}
	var crds []string
	for _, kind := range []string{"environmentreleases", "environmentregistrations", "cellenvironments"} {
		p, err := filepath.Abs(filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_"+kind+".yaml"))
		if err != nil {
			return 0, err
		}
		crds = append(crds, p)
	}
	env := &envtest.Environment{CRDDirectoryPaths: crds, ErrorIfCRDPathMissing: true}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	adminCfg = cfg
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
			if req.Method == http.MethodDelete {
				deletes.add(req.URL.Path)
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

// noCleanup keeps what the first test serves past its end: the API server calls the barrier
// in every test.
type noCleanup struct{ testing.TB }

func (noCleanup) Cleanup(func()) {}

var (
	barrierOnce sync.Once
	barrierErr  error
)

func startBarrier(t *testing.T) {
	t.Helper()
	barrierOnce.Do(func() { barrierErr = serveBarrier(t) })
	if barrierErr != nil {
		t.Fatal(barrierErr)
	}
}

// serveBarrier serves the barrier, registers it for the operator's writes, and waits until it
// refuses an operator write that names no attempt.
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
	srv := webhooktest.Serve(noCleanup{t}, mux)
	url, cleanupURL := srv.Base+"/barrier", srv.Base+"/cleanup"
	// The cell registers the cleanup webhooks with the barrier's (barrierserver): the operator's
	// CREATE and DELETE of a namespace go through them.
	hooks := barrier.Webhooks(admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: srv.CA}, []string{operatorName}, platformNamespace)
	hooks = append(hooks, barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &cleanupURL, CABundle: srv.CA}, operatorName, exempt)...)
	if err := admin.Create(ctx, &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cellretirement-barrier"}, Webhooks: hooks,
	}); err != nil {
		return err
	}
	probe := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cellretirement-probe", Labels: map[string]string{barrier.EnvironmentLabel: "probe"}}}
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

// fixture is one environment of the cell: its App namespace, as the registry writer labels
// it, and its registration.
type fixture struct {
	environment string
	app         *corev1.Namespace
	reg         *loopruntimev1.EnvironmentRegistration
	retirer     *cellretirement.Retirer
	writes      *barrier.Store
	operator    rbacv1.Subject
}

// newFixture creates an environment registered at epoch with its App namespace, under the
// leader generation 1.
func newFixture(t *testing.T, epoch int64) *fixture {
	t.Helper()
	startBarrier(t)
	ctx := context.Background()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	f := &fixture{environment: "00000000-0000-4000-8000-" + hex.EncodeToString(b)}
	f.app = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "r-" + hex.EncodeToString(b) + "-app", Labels: map[string]string{
		deliveryagent.DeliveryNamespaceLabel: "true", barrier.EnvironmentLabel: f.environment,
	}}}
	if err := admin.Create(ctx, f.app); err != nil {
		t.Fatal(err)
	}
	f.reg = &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: f.app.Name, Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: loopruntimev1.EnvironmentIdentity{TenantID: "tn-retirement", ProjectID: "retirement", EnvironmentUID: f.environment},
			CellID:   "cell-0", Epoch: epoch, RestoreGeneration: 4,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: f.app.Name, UID: string(f.app.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"},
			Limits: loopruntimev1.EnvironmentLimits{
				MaxReplicas: 5, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
				ContainerEphemeralStorage: resource.MustParse("1Gi"),
			},
		},
	}
	if err := admin.Create(ctx, f.reg); err != nil {
		t.Fatal(err)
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
	f.operator = rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorName}
	f.retirer = &cellretirement.Retirer{
		Client: operator, Dynamic: dyn, Writes: f.writes, Generation: 1, Operator: f.operator,
		Verifier: &barrier.Verifier{Client: operator, Discovery: disc, Dynamic: dyn},
	}
	return f
}

// tombstone records, as core does, the deletion up to the key (epoch, revision).
func (f *fixture) tombstone(t *testing.T, epoch, revision int64) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Get(ctx, client.ObjectKeyFromObject(f.reg), f.reg); err != nil {
		t.Fatal(err)
	}
	f.reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: epoch, DeletedAtRevision: revision}
	if err := admin.Update(ctx, f.reg); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) step(t *testing.T) envdeletion.Outcome {
	t.Helper()
	out, err := f.retirer.Step(context.Background(), f.reg)
	if err != nil {
		t.Fatalf("step of the retirement of %s: %v", f.environment, err)
	}
	return out
}

// record reads the environment's record, and false when it has none.
func (f *fixture) record(t *testing.T) (barrier.Record, bool) {
	t.Helper()
	r, err := f.writes.Get(context.Background(), f.environment)
	if apierrors.IsNotFound(err) {
		return barrier.Record{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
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
// namespace holds, the hold among it.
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

// finalize ends a collected namespace, as the namespace controller does once it is empty, and
// waits until it is gone.
func finalize(t *testing.T, ns *corev1.Namespace) {
	t.Helper()
	ctx := context.Background()
	live := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns.Name}, live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Finalizers = nil
	clientset, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Namespaces().Finalize(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("finalize namespace %s: %v", ns.Name, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := admin.Get(ctx, client.ObjectKey{Name: ns.Name}, &corev1.Namespace{})
		if apierrors.IsNotFound(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s still present after it was finalized: %v", ns.Name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
