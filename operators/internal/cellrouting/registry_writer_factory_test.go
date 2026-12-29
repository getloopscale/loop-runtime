// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

const (
	writerNamespace = "loop-runtime-system"
	writerAccount   = "loop-runtime-cell-registry-writer"
	writerSecret    = "cell-1-registry-writer-kubeconfig"
)

// issuedAt is when the bootstrap issued the first token of each test.
var issuedAt = time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)

// boundToken is an unsigned JWT with the claims of a bound token of namespace/name, issued at
// issued for lifetime: what the factory reads (the cell verifies the signature).
func boundToken(namespace, name string, issued time.Time, lifetime time.Duration) string {
	payload, err := json.Marshal(map[string]any{
		"iat": issued.Unix(), "exp": issued.Add(lifetime).Unix(),
		"sub": "system:serviceaccount:" + namespace + ":" + name,
	})
	if err != nil {
		panic(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(payload) + "." + enc([]byte("signature"))
}

// fakeIssuer stands for the cell's TokenRequest API: it records each request and the token
// that authenticated it, and issues a token of the requested ServiceAccount from the clock.
type fakeIssuer struct {
	clock *clocktesting.FakeClock
	fail  error

	mu       sync.Mutex
	requests []string
}

func (i *fakeIssuer) Issue(_ context.Context, cfg *rest.Config, namespace, name string, lifetime time.Duration) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.requests = append(i.requests, cfg.BearerToken+" asks for "+namespace+"/"+name+" for "+lifetime.String())
	if i.fail != nil {
		return "", i.fail
	}
	return boundToken(namespace, name, i.clock.Now(), lifetime), nil
}

func (i *fakeIssuer) count() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return len(i.requests)
}

// cellServer is the cell's API server: it records the bearer token of each request.
type cellServer struct {
	*httptest.Server
	mu     sync.Mutex
	tokens []string
}

func newCellServer(t *testing.T) *cellServer {
	t.Helper()
	s := &cellServer{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.tokens = append(s.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// tokenOf returns the token a request of c reaches the cell with.
func (s *cellServer) tokenOf(t *testing.T, c client.Client) string {
	t.Helper()
	_ = c.Get(context.Background(), client.ObjectKey{Name: "probe"}, &corev1.Namespace{})
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tokens) == 0 {
		t.Fatal("the client reached no cell")
	}
	return s.tokens[len(s.tokens)-1]
}

type writerFixture struct {
	factory *CellAwareRegistryWriterFactory
	mgmt    client.Client
	issuer  *fakeIssuer
	clock   *clocktesting.FakeClock
	cell    *cellServer
	first   string
}

// newWriterFixture is the platform side of cell-1, an Operator cell whose registry writer
// Secret holds a token issued at issuedAt for RegistryWriterTokenLifetime. Its main kubeconfig
// carries the GitOps identity's token, which the factory must never use.
func newWriterFixture(t *testing.T, funcs *interceptor.Funcs) *writerFixture {
	t.Helper()
	cell := newCellServer(t)
	first := boundToken(writerNamespace, writerAccount, issuedAt, RegistryWriterTokenLifetime)
	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cell-1-kubeconfig", Namespace: writerNamespace},
			Data:       map[string][]byte{kubeconfigKey: kubeconfigFor(cell.URL, boundToken(writerNamespace, "loop-runtime-ctrl-runtime", issuedAt, RegistryWriterTokenLifetime))},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: writerSecret, Namespace: writerNamespace, UID: "writer-secret"},
			Data:       map[string][]byte{kubeconfigKey: kubeconfigFor(cell.URL, first)},
		},
		writerCredential("cell-1", loopruntimev1.CellDeliveryOperator, &loopruntimev1.ClusterRegistryWriter{
			SecretRef: loopruntimev1.SecretReference{Name: writerSecret, Namespace: writerNamespace},
		}),
		writerCredential("cell-0", loopruntimev1.CellDeliveryGitOps, nil),
	}
	b := fake.NewClientBuilder().WithScheme(newSchemeForTest(t)).WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	mgmt := b.Build()
	clk := clocktesting.NewFakeClock(issuedAt.Add(time.Hour))
	issuer := &fakeIssuer{clock: clk}
	f := &CellAwareRegistryWriterFactory{Mgmt: mgmt, Namespace: writerNamespace, Issuer: issuer, Clock: clk}
	return &writerFixture{factory: f, mgmt: mgmt, issuer: issuer, clock: clk, cell: cell, first: first}
}

func writerCredential(cell string, delivery loopruntimev1.CellDelivery, writer *loopruntimev1.ClusterRegistryWriter) *loopruntimev1.ClusterCredential {
	return &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: cell, Namespace: writerNamespace},
		Spec: loopruntimev1.ClusterCredentialSpec{
			ClusterName: "loop-runtime-" + cell, APIServer: "https://127.0.0.1:6443", CellID: cell,
			SecretRef: loopruntimev1.SecretReference{Name: cell + "-kubeconfig", Namespace: writerNamespace},
			Scope:     loopruntimev1.CredentialScope{Operators: true}, Delivery: delivery, RegistryWriter: writer,
		},
	}
}

func (x *writerFixture) writer(t *testing.T) client.Client {
	t.Helper()
	c, err := x.factory.RegistryWriterFor(context.Background(), "cell-1")
	if err != nil {
		t.Fatalf("RegistryWriterFor(cell-1): %v", err)
	}
	return c
}

// storedToken is the token of the registry writer Secret.
func (x *writerFixture) storedToken(t *testing.T) string {
	t.Helper()
	s := &corev1.Secret{}
	if err := x.mgmt.Get(context.Background(), client.ObjectKey{Namespace: writerNamespace, Name: writerSecret}, s); err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(s.Data[kubeconfigKey])
	if err != nil {
		t.Fatal(err)
	}
	return cfg.BearerToken
}

func TestRegistryWriterFactoryReachesTheCellAsTheWriterBeforeHalfTheLifetime(t *testing.T) {
	x := newWriterFixture(t, nil)
	if got := x.cell.tokenOf(t, x.writer(t)); got != x.first {
		t.Errorf("the registry writer client reached the cell with token %q, want the writer's from %s", got, writerSecret)
	}
	x.clock.SetTime(issuedAt.Add(RegistryWriterTokenLifetime/2 - time.Second))
	x.writer(t)
	if n := x.issuer.count(); n != 0 {
		t.Errorf("the factory asked for %d tokens before half the lifetime, want none: %v", n, x.issuer.requests)
	}
	if got := testutil.ToFloat64(registryWriterTokenExpiry.WithLabelValues("cell-1")); got != float64(issuedAt.Add(RegistryWriterTokenLifetime).Unix()) {
		t.Errorf("the expiry metric of cell-1 is %v, want the token's expiry %d", got, issuedAt.Add(RegistryWriterTokenLifetime).Unix())
	}
}

func TestRegistryWriterFactoryRenewsTheTokenAtHalfItsLifetime(t *testing.T) {
	x := newWriterFixture(t, nil)
	x.writer(t)
	renewal := issuedAt.Add(RegistryWriterTokenLifetime / 2)
	x.clock.SetTime(renewal)
	c := x.writer(t)

	want := []string{x.first + " asks for " + writerNamespace + "/" + writerAccount + " for 24h0m0s"}
	if strings.Join(x.issuer.requests, "|") != strings.Join(want, "|") {
		t.Fatalf("token requests %v, want one, as the writer itself, for its own ServiceAccount: %v", x.issuer.requests, want)
	}
	next := boundToken(writerNamespace, writerAccount, renewal, RegistryWriterTokenLifetime)
	if got := x.cell.tokenOf(t, c); got != next {
		t.Errorf("after the renewal the client reached the cell with %q, want the renewed token", got)
	}
	if got := x.storedToken(t); got != next {
		t.Errorf("the Secret holds %q after the renewal, want the renewed token, so a restart keeps it", got)
	}
	if got := testutil.ToFloat64(registryWriterTokenExpiry.WithLabelValues("cell-1")); got != float64(renewal.Add(RegistryWriterTokenLifetime).Unix()) {
		t.Errorf("the expiry metric of cell-1 is %v, want the renewed token's expiry", got)
	}
	x.writer(t)
	if n := x.issuer.count(); n != 1 {
		t.Errorf("the factory asked for %d tokens, want the renewed one to last until its own half-life", n)
	}
}

func TestRegistryWriterFactoryKeepsTheHeldTokenWhenRenewalFails(t *testing.T) {
	x := newWriterFixture(t, nil)
	x.issuer.fail = errors.New("the cell refused the token request")
	before := testutil.ToFloat64(registryWriterRenewalFailures.WithLabelValues("cell-1"))
	x.clock.SetTime(issuedAt.Add(RegistryWriterTokenLifetime * 3 / 4))
	c := x.writer(t)
	if got := x.cell.tokenOf(t, c); got != x.first {
		t.Errorf("after a failed renewal the client reached the cell with %q, want the held token, still valid", got)
	}
	if got := testutil.ToFloat64(registryWriterRenewalFailures.WithLabelValues("cell-1")) - before; got != 1 {
		t.Errorf("the renewal failure metric of cell-1 rose by %v, want 1", got)
	}
	if got := x.storedToken(t); got != x.first {
		t.Errorf("the Secret holds %q after a failed renewal, want the held token", got)
	}
}

func TestRegistryWriterFactoryRefusesAnExpiredToken(t *testing.T) {
	x := newWriterFixture(t, nil)
	x.issuer.fail = errors.New("the cell refused the token request")
	x.clock.SetTime(issuedAt.Add(RegistryWriterTokenLifetime))
	if _, err := x.factory.RegistryWriterFor(context.Background(), "cell-1"); !errors.Is(err, ErrRegistryWriterTokenExpired) {
		t.Errorf("RegistryWriterFor with the token expired: %v, want ErrRegistryWriterTokenExpired", err)
	}
	if n := x.issuer.count(); n != 0 {
		t.Errorf("the factory asked for a token with an expired one %d times, want never", n)
	}
}

// The Secret is read through the manager's cache, which can still hold the token the factory
// replaced: the factory keeps using the renewed one and asks for no other.
func TestRegistryWriterFactoryKeepsTheRenewedTokenWhileTheCacheLags(t *testing.T) {
	var stale *corev1.Secret
	funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if s, ok := obj.(*corev1.Secret); ok && key.Name == writerSecret && stale != nil {
			stale.DeepCopyInto(s)
			return nil
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	x := newWriterFixture(t, funcs)
	snapshot := &corev1.Secret{}
	if err := x.mgmt.Get(context.Background(), client.ObjectKey{Namespace: writerNamespace, Name: writerSecret}, snapshot); err != nil {
		t.Fatal(err)
	}
	stale = snapshot
	renewal := issuedAt.Add(RegistryWriterTokenLifetime / 2)
	x.clock.SetTime(renewal)
	x.writer(t)
	x.clock.Step(time.Minute)
	c := x.writer(t)
	if n := x.issuer.count(); n != 1 {
		t.Errorf("the factory asked for %d tokens while the cache held the old one, want 1", n)
	}
	if got, want := x.cell.tokenOf(t, c), boundToken(writerNamespace, writerAccount, renewal, RegistryWriterTokenLifetime); got != want {
		t.Errorf("the client reached the cell with %q while the cache lagged, want the renewed token", got)
	}
}

func TestRegistryWriterFactoryRefusesACellWithoutAWriter(t *testing.T) {
	x := newWriterFixture(t, nil)
	if _, err := x.factory.RegistryWriterFor(context.Background(), "cell-0"); !errors.Is(err, ErrNoRegistryWriter) {
		t.Errorf("RegistryWriterFor(cell-0), a GitOps cell: %v, want ErrNoRegistryWriter", err)
	}
}

func TestRegistryWriterFactoryRefusesAWriterSecretOutsideThePlatformNamespace(t *testing.T) {
	x := newWriterFixture(t, nil)
	cc := &loopruntimev1.ClusterCredential{}
	if err := x.mgmt.Get(context.Background(), client.ObjectKey{Namespace: writerNamespace, Name: "cell-1"}, cc); err != nil {
		t.Fatal(err)
	}
	cc.Spec.RegistryWriter.SecretRef.Namespace = "tenant-a"
	if err := x.mgmt.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	if _, err := x.factory.RegistryWriterFor(context.Background(), "cell-1"); !errors.Is(err, ErrKubeconfigSecretOutsidePlatformNamespace) {
		t.Errorf("RegistryWriterFor with the writer Secret in tenant-a: %v, want ErrKubeconfigSecretOutsidePlatformNamespace", err)
	}
}

func TestRegistryWriterFactoryRefusesATokenWithoutABoundedLifetime(t *testing.T) {
	for name, token := range map[string]string{
		"an opaque token":        "gitops-identity",
		"a token without expiry": boundToken(writerNamespace, writerAccount, issuedAt, 0),
		"a user's token":         userToken(),
	} {
		if _, err := parseTokenClaims(token); !errors.Is(err, ErrRegistryWriterToken) {
			t.Errorf("%s: %v, want ErrRegistryWriterToken", name, err)
		}
	}
}

// userToken is a token with a bounded lifetime whose subject is not a ServiceAccount.
func userToken() string {
	payload, _ := json.Marshal(map[string]any{"iat": issuedAt.Unix(), "exp": issuedAt.Add(time.Hour).Unix(), "sub": "admin"})
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{}`)) + "." + enc(payload) + "." + enc([]byte("s"))
}

// RenewAll renews the token of every cell with a writer, even with no reconcile asking.
func TestRegistryWriterFactoryRenewsEveryWriterCellOnItsOwn(t *testing.T) {
	x := newWriterFixture(t, nil)
	x.clock.SetTime(issuedAt.Add(RegistryWriterTokenLifetime / 2))
	x.factory.RenewAll(context.Background())
	if n := x.issuer.count(); n != 1 {
		t.Errorf("RenewAll asked for %d tokens, want one, for cell-1 alone", n)
	}
	if got, want := x.storedToken(t), boundToken(writerNamespace, writerAccount, issuedAt.Add(RegistryWriterTokenLifetime/2), RegistryWriterTokenLifetime); got != want {
		t.Errorf("after RenewAll the Secret holds %q, want the renewed token", got)
	}
}

// Each writer cell exports its renewal failures from the moment the factory knows it, at 0, so
// the alert on them reads a series before the first failure, and a cell that exports none is
// a cell the factory never reached. A GitOps cell has no writer and exports nothing.
func TestTheRenewalFailuresOfEachWriterCellStartAtZero(t *testing.T) {
	registryWriterRenewalFailures.Reset()
	t.Cleanup(registryWriterRenewalFailures.Reset)
	x := newWriterFixture(t, nil)
	x.factory.RenewAll(context.Background())
	if n := x.issuer.count(); n != 0 {
		t.Fatalf("the factory asked for %d tokens before half the lifetime, want none", n)
	}
	if n := testutil.CollectAndCount(registryWriterRenewalFailures); n != 1 {
		t.Fatalf("the renewal failures have %d series after the factory reached cell-1, want one, of cell-1", n)
	}
	if got := testutil.ToFloat64(registryWriterRenewalFailures.WithLabelValues("cell-1")); got != 0 {
		t.Errorf("the renewal failures of cell-1 are %v with no failure, want 0", got)
	}
}
