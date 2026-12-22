// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package kindtest runs the guards of the cell operator that need real controllers against a
// kind cell (infra/tests/kind/operator-apply/install.sh): cert-manager, Traefik with two
// replicas and the Argo Rollouts controller, which runs AnalysisRuns.
//
// The test process serves the operator's webhooks to the cell's API server, registered as the
// operator registers them, and writes as the operator's user by impersonation. Every run
// labels its namespaces with its own run ID and narrows its webhooks to them, so a mutant run
// started by the mutation controls never meets the webhooks of the run that started it.
package kindtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "loop-runtime-operator"
	// runLabel carries the run ID on every namespace a run creates.
	runLabel = "kindtest.runtime.getloopscale.com/run"
)

var (
	scheme      = runtime.NewScheme()
	adminCfg    *rest.Config
	operatorCfg *rest.Config
	admin       client.Client
	dyn         dynamic.Interface
	disc        discovery.DiscoveryInterface
	runID       string
	holds       = &holdPoint{}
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
	if os.Getenv("KIND_NODE") == "" {
		return 0, errors.New("KIND_NODE must name the kind node container (install.sh <cluster> makes <cluster>-control-plane)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	cfg, err := config.GetConfig()
	if err != nil {
		return 0, fmt.Errorf("kubeconfig of the kind cell: %w", err)
	}
	adminCfg = cfg
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if dyn, err = dynamic.NewForConfig(cfg); err != nil {
		return 0, err
	}
	if disc, err = discovery.NewDiscoveryClientForConfig(cfg); err != nil {
		return 0, err
	}
	// The operator is its own user: the barrier fences its requests and no one else's.
	operatorCfg = rest.CopyConfig(cfg)
	operatorCfg.Impersonate = rest.ImpersonationConfig{UserName: operatorName, Groups: []string{"system:masters"}}
	operatorCfg.Timeout = 60 * time.Second
	barrier.SendAuditIDs(operatorCfg)

	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return 0, err
	}
	runID = hex.EncodeToString(b)

	ctx := context.Background()
	err = admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return 0, err
	}
	stop, err := startWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	defer stop()
	return m.Run(), nil
}

// kindGateway is the IPv4 address of this host on the kind docker network: the API server
// in the node container reaches the webhooks there.
func kindGateway() (string, error) {
	out, err := exec.Command("docker", "network", "inspect", "kind",
		"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker network inspect kind: %w", err)
	}
	for _, gw := range strings.Fields(string(out)) {
		if ip := net.ParseIP(gw); ip != nil && ip.To4() != nil {
			return gw, nil
		}
	}
	return "", fmt.Errorf("the kind network has no IPv4 gateway: %q", out)
}

// startWebhooks serves the barrier and a hold point, and registers them: the barrier as
// barrier.Webhooks registers it, narrowed to this run's namespaces; the hold point for the
// operator's CREATE of AnalysisRuns, which a test holds before they are stored. The API
// server calls validating webhooks in parallel, so a held CREATE is already on record if the
// barrier admitted it.
func startWebhooks(ctx context.Context) (func(), error) {
	ip, err := kindGateway()
	if err != nil {
		return nil, err
	}
	pair, caPEM, err := selfSigned(ip)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return nil, err
	}
	handler, err := barrier.Handler(barrier.WebhookConfig{
		Writer:      operatorName,
		Record:      &barrier.Store{Client: admin, Namespace: platformNamespace},
		Environment: environmentOf,
	})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/barrier", handler)
	mux.HandleFunc("/hold", holds.serve)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()

	url := func(path string) admissionregistrationv1.WebhookClientConfig {
		u := fmt.Sprintf("https://%s%s", ln.Addr(), path)
		return admissionregistrationv1.WebhookClientConfig{URL: &u, CABundle: caPEM}
	}
	thisRun := metav1.LabelSelectorRequirement{Key: runLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{runID}}
	hooks := barrier.Webhooks(url("/barrier"), operatorName)
	for i := range hooks {
		hooks[i].NamespaceSelector.MatchExpressions = append(hooks[i].NamespaceSelector.MatchExpressions, thisRun)
	}
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(30)
	namespaced := admissionregistrationv1.NamespacedScope
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"argoproj.io"}, APIVersions: []string{"*"}, Resources: []string{"analysisruns"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{thisRun}},
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q", operatorName)}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-" + runID}, Webhooks: hooks,
	}
	if err := admin.Create(ctx, cfg); err != nil {
		_ = srv.Close()
		return nil, fmt.Errorf("webhook configuration: %w", err)
	}
	stop := func() {
		_ = admin.Delete(context.Background(), cfg)
		_ = srv.Close()
	}
	if err := probe(ctx); err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

// probe waits until the API server sends the operator's writes to the barrier: a CREATE
// without an attempt in its field manager is refused by it.
func probe(ctx context.Context) error {
	env := "probe-" + runID
	ns, err := namespace(ctx, "probe", env)
	if err != nil {
		return err
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		return err
	}
	op, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		err := op.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("probe-%d", i)}})
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the barrier webhook refused no write without an attempt within two minutes (last answer: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// environmentOf maps a namespace of this run to its environment, the value of its
// environment label.
func environmentOf(ns string) (string, bool) {
	n := &corev1.Namespace{}
	if err := admin.Get(context.Background(), client.ObjectKey{Name: ns}, n); err != nil {
		return "", false
	}
	if n.Labels[runLabel] != runID {
		return "", false
	}
	env, ok := n.Labels[barrier.EnvironmentLabel]
	return env, ok && env != ""
}

// namespace creates the namespace prefix-<run ID> of environment env, in this run.
func namespace(ctx context.Context, prefix, env string) (string, error) {
	name := prefix + "-" + runID
	n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels: map[string]string{runLabel: runID, barrier.EnvironmentLabel: env}}}
	if err := admin.Create(ctx, n); err != nil {
		return "", fmt.Errorf("namespace %s: %w", name, err)
	}
	return name, nil
}

func writes() *barrier.Store { return &barrier.Store{Client: admin, Namespace: platformNamespace} }

func operatorClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verifier() *barrier.Verifier {
	return &barrier.Verifier{Client: admin, Discovery: disc, Dynamic: dyn}
}

// holdPoint holds the requests it is sent until the test releases them.
type holdPoint struct {
	mu      sync.Mutex
	held    chan struct{}
	release chan struct{}
}

// arm makes the next request wait; held closes when it arrives, and release lets it go.
func (h *holdPoint) arm() (held <-chan struct{}, release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held, h.release = make(chan struct{}), make(chan struct{})
	r := h.release
	var once sync.Once
	return h.held, func() { once.Do(func() { close(r) }) }
}

func (h *holdPoint) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	held, release := h.held, h.release
	h.held, h.release = nil, nil
	h.mu.Unlock()
	if held != nil {
		close(held)
		<-release
	}
	allow(w, r)
}

// allow answers an AdmissionReview with its request's UID, allowed.
func allow(w http.ResponseWriter, r *http.Request) {
	var review struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Request    struct {
			UID string `json:"uid"`
		} `json:"request"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&review); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"response":{"uid":%q,"allowed":true}}`, review.APIVersion, review.Kind, review.Request.UID)
}

func selfSigned(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kindtest"},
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
