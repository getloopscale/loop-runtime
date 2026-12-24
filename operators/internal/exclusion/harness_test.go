// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
)

// The tests run against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs). No controller runs: a deleted
// namespace stays Terminating, and the tests play the namespace controller where they need
// it. The exclusion webhook is served by the test process.

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "loop-runtime-operator"
	intruderName      = "someone-else"
	// controllerName is a controller the barrier fences (cert-manager in a cell).
	controllerName = "system:serviceaccount:cert-manager:cert-manager"
	// deadLabel marks the namespace of a test that runs with the webhook down.
	deadLabel = "exclusion-test.runtime.getloopscale.com/down"
)

var (
	scheme      = runtime.NewScheme()
	admin       client.Client
	operator    client.Client
	intruder    client.Client
	controller  client.Client
	adminCfg    *rest.Config
	namespaceSq atomic.Int64
)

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
	env := &envtest.Environment{}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	adminCfg = cfg
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	for _, u := range []struct {
		name string
		c    *client.Client
	}{{operatorName, &operator}, {intruderName, &intruder}, {controllerName, &controller}} {
		user, err := env.AddUser(envtest.User{Name: u.name, Groups: []string{"system:masters"}}, cfg)
		if err != nil {
			return 0, fmt.Errorf("user %s: %w", u.name, err)
		}
		if *u.c, err = client.New(user.Config(), client.Options{Scheme: scheme}); err != nil {
			return 0, err
		}
	}
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}); err != nil {
		return 0, err
	}
	stop, err := startWebhook(ctx)
	if err != nil {
		return 0, err
	}
	defer stop()
	return m.Run(), nil
}

// startWebhook serves the exclusion webhook, registers it and waits until it refuses a
// foreign CREATE.
func startWebhook(ctx context.Context) (func(), error) {
	pair, caPEM, err := selfSigned("127.0.0.1")
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	handler, err := exclusion.Admission{Operator: operatorName, Controllers: []string{controllerName}}.Handler()
	if err != nil {
		return nil, err
	}
	// The probe below waits until the API server calls the webhook, for an object and for a
	// namespace, whatever the webhook answers.
	var sawObject, sawNamespace atomic.Bool
	seen := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		review := &admissionv1.AdmissionReview{}
		if json.Unmarshal(body, review) == nil && review.Request != nil {
			if review.Request.Resource.Resource == "namespaces" && strings.HasPrefix(review.Request.Name, "probe-") {
				sawNamespace.Store(true)
			} else if strings.HasPrefix(review.Request.Namespace, "probe-") {
				sawObject.Store(true)
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: seen, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	stop := func() { _ = srv.Close() }

	url := fmt.Sprintf("https://%s/", ln.Addr())
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "exclusion-test"},
		Webhooks:   exclusion.Webhooks(admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM}),
	}
	if err := admin.Create(ctx, cfg); err != nil {
		stop()
		return nil, fmt.Errorf("webhook configuration: %w", err)
	}
	ns, err := newNamespace(ctx, "probe")
	if err != nil {
		stop()
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; !sawObject.Load() || !sawNamespace.Load(); i++ {
		if time.Now().After(deadline) {
			stop()
			return nil, errors.New("the API server did not call the exclusion webhook within two minutes")
		}
		_ = intruder.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("probe-%d", i)}})
		n := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: ns}, n); err != nil {
			stop()
			return nil, err
		}
		n.Annotations = map[string]string{"probe": fmt.Sprint(i)}
		_ = intruder.Update(ctx, n)
		time.Sleep(500 * time.Millisecond)
	}
	return stop, nil
}

// newNamespace creates a namespace of an environment of the same name, the way the operator
// does: with the label from the start.
func newNamespace(ctx context.Context, prefix string) (string, error) {
	name := fmt.Sprintf("%s-%d", prefix, namespaceSq.Add(1))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{exclusion.ExclusiveLabel: name}}}
	return name, operator.Create(ctx, ns)
}

// environment creates the namespace of an environment, opens its barrier record and holds
// the namespace, as the operator does.
func environment(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	name, err := newNamespace(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, name, 1, name); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operator, Record: writes(), Environment: name, Generation: 1}
	if err := w.Hold(ctx, name, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorName}); err != nil {
		t.Fatal(err)
	}
	return name
}

func writes() *barrier.Store {
	return &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
}

func verifier(t *testing.T) *barrier.Verifier {
	t.Helper()
	disc, err := discovery.NewDiscoveryClientForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	return &barrier.Verifier{Client: admin, Discovery: disc, Dynamic: dyn}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// failingList answers every listing of one resource with a 503.
type failingList struct {
	dynamic.Interface
	resource string
}

func (f failingList) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := f.Interface.Resource(gvr)
	if gvr.Resource != f.resource {
		return r
	}
	return failingResource{r}
}

type failingResource struct {
	dynamic.NamespaceableResourceInterface
}

func (f failingResource) Namespace(ns string) dynamic.ResourceInterface {
	return failingNamespaced{f.NamespaceableResourceInterface.Namespace(ns)}
}

type failingNamespaced struct{ dynamic.ResourceInterface }

func (failingNamespaced) List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return nil, apierrors.NewServiceUnavailable("the listing is unavailable")
}

// hookedList runs before ahead of every listing and after on every listing's answer, and
// can answer a listing with a page that says more follow.
type hookedList struct {
	dynamic.Interface
	before func()
	after  func(schema.GroupVersionResource, *unstructured.UnstructuredList)
	paged  bool
}

func (h hookedList) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return hookedListResource{h.Interface.Resource(gvr), h, gvr}
}

type hookedListResource struct {
	dynamic.NamespaceableResourceInterface
	h   hookedList
	gvr schema.GroupVersionResource
}

func (r hookedListResource) Namespace(ns string) dynamic.ResourceInterface {
	return hookedListNamespaced{r.NamespaceableResourceInterface.Namespace(ns), r.h, r.gvr}
}

type hookedListNamespaced struct {
	dynamic.ResourceInterface
	h   hookedList
	gvr schema.GroupVersionResource
}

func (n hookedListNamespaced) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if n.h.before != nil {
		n.h.before()
	}
	list, err := n.ResourceInterface.List(ctx, opts)
	if err == nil && n.h.after != nil {
		n.h.after(n.gvr, list)
	}
	if err == nil && n.h.paged {
		list.SetContinue("more")
	}
	return list, err
}

// withoutCore is a discovery that leaves the core group out, as a client that met a 404 on
// /api would.
type withoutCore struct{ discovery.DiscoveryInterface }

func (d withoutCore) ServerPreferredNamespacedResources() ([]*metav1.APIResourceList, error) {
	lists, err := d.DiscoveryInterface.ServerPreferredNamespacedResources()
	var out []*metav1.APIResourceList
	for _, l := range lists {
		if l.GroupVersion != "v1" {
			out = append(out, l)
		}
	}
	return out, err
}

func selfSigned(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "exclusion-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(3 * time.Hour),
		IPAddresses: []net.IP{net.ParseIP(ip)}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return pair, certPEM, err
}

// controllerDeletesHold plays the namespace controller's listing of a terminating namespace:
// it deletes the hold, which its finalizer keeps until the operator releases it.
func controllerDeletesHold(t *testing.T, namespace string) {
	t.Helper()
	if err := admin.Delete(context.Background(), &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: barrier.HoldName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}
