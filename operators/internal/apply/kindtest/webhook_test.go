// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
	"github.com/getloopscale/loop-runtime/operators/internal/apply"
	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
)

// holdingWebhook is a validating webhook, served by the test process, that admits every
// Middleware of one namespace and holds the CREATE of a Middleware named held-* until released.
type holdingWebhook struct {
	mu       sync.Mutex
	seen     int
	held     chan struct{}
	released chan struct{}
	once     sync.Once
}

// kindGateway is the IPv4 address of the runner on the kind docker network, where the API
// server reaches the test process.
func kindGateway(t *testing.T) string {
	t.Helper()
	gw, err := webhookHost()
	if err != nil {
		t.Fatal(err)
	}
	return gw
}

// webhookHost is the address the API server reaches the test process at:
// OPERATOR_APPLY_WEBHOOK_HOST when set (a cluster other than kind), else the IPv4 gateway of
// the kind docker network.
func webhookHost() (string, error) {
	if h := os.Getenv("OPERATOR_APPLY_WEBHOOK_HOST"); h != "" {
		return h, nil
	}
	out, err := exec.Command("docker", "network", "inspect", "kind",
		"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker network inspect kind: %w", err)
	}
	for _, f := range strings.Fields(string(out)) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			return f, nil
		}
	}
	return "", fmt.Errorf("the kind network has no IPv4 gateway: %q", out)
}

func selfSigned(t *testing.T, ip string) (tls.Certificate, []byte) {
	t.Helper()
	pair, caPEM, err := selfSignedFor(ip)
	if err != nil {
		t.Fatal(err)
	}
	return pair, caPEM
}

func selfSignedFor(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "holding-webhook"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(3 * time.Hour),
		IPAddresses:           []net.IP{net.ParseIP(ip)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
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
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return pair, certPEM, nil
}

func startHoldingWebhook(t *testing.T, ns string) *holdingWebhook {
	t.Helper()
	h := &holdingWebhook{held: make(chan struct{}, 1), released: make(chan struct{})}
	gw := kindGateway(t)
	pair, caPEM := selfSigned(t, gw)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{
		Handler:           http.HandlerFunc(h.serve),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		h.release()
		_ = srv.Close()
	})

	c := newClient(t)
	url := fmt.Sprintf("https://%s:%d/validate", gw, port)
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "holding-" + ns},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:         "hold.kindtest.getloopscale.com",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups: []string{"traefik.io"}, APIVersions: []string{"v1alpha1"}, Resources: []string{"middlewares"},
				},
			}},
			NamespaceSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](30),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := c.Create(context.Background(), cfg); err != nil {
		t.Fatalf("webhook configuration: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cfg) })

	// The API server picks the configuration up asynchronously: wait until a probe CREATE
	// passes through the webhook.
	waitFor(t, time.Minute, "the webhook to see a CREATE", func() (bool, error) {
		probe := object(gvkMiddleware, ns, "", map[string]any{"headers": map[string]any{}})
		probe.SetGenerateName("probe-")
		if err := c.Create(context.Background(), probe); err != nil {
			return false, err
		}
		_ = c.Delete(context.Background(), probe)
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.seen > 0, nil
	})
	return h
}

func (h *holdingWebhook) serve(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "bad review", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	h.seen++
	h.mu.Unlock()
	if strings.HasPrefix(review.Request.Name, "held-") {
		select {
		case h.held <- struct{}{}:
		default:
		}
		select {
		case <-h.released:
		case <-time.After(25 * time.Second):
		}
	}
	review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}
	review.Request = nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

func (h *holdingWebhook) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-h.held:
	case <-time.After(time.Minute):
		t.Fatal("no CREATE reached the holding webhook in a minute")
	}
}

func (h *holdingWebhook) release() {
	h.once.Do(func() { close(h.released) })
}

// createUIDAnswers switches the create-uid webhook: while false it answers 503, and the API
// server, under failurePolicy Ignore, admits the request without its audit annotation, as it
// would with the webhook down.
var createUIDAnswers atomic.Bool

// startCreateUIDWebhook serves the operator's create-uid webhook from the test process for
// the whole run and registers it for the CREATE of every namespaced kind of the type matrix,
// then waits until a CREATE's audit event carries its annotation.
func startCreateUIDWebhook(ctx context.Context, c client.Client, audit auditLog) (func(), error) {
	createUIDAnswers.Store(true)
	host, err := webhookHost()
	if err != nil {
		return nil, err
	}
	pair, caPEM, err := selfSignedFor(host)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	handler := createuid.Handler()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !createUIDAnswers.Load() {
				http.Error(w, "switched off by the test", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, r)
		}),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()

	groups := map[string][]string{}
	for _, k := range objectcontract.Kinds() {
		if k.Namespaced {
			groups[k.Group] = append(groups[k.Group], k.Resource)
		}
	}
	var rules []admissionregistrationv1.RuleWithOperations
	for group, resources := range groups {
		rules = append(rules, admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{group}, APIVersions: []string{"*"}, Resources: resources,
				Scope: ptr.To(admissionregistrationv1.NamespacedScope)},
		})
	}
	url := fmt.Sprintf("https://%s:%d/validate", host, ln.Addr().(*net.TCPAddr).Port)
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-create-uid"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:         createuid.WebhookName,
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules:        rules,
			NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"},
			}}},
			// The webhook never refuses; when it cannot answer, the request goes on without
			// the annotation, and the operator keeps that CREATE open with its diagnosis.
			FailurePolicy:           ptr.To(admissionregistrationv1.Ignore),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](5),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := c.Create(ctx, cfg); err != nil {
		_ = srv.Close()
		return nil, fmt.Errorf("create-uid webhook configuration: %w", err)
	}
	stop := func() {
		_ = c.Delete(context.Background(), cfg)
		_ = srv.Close()
	}
	// The API server picks the configuration up asynchronously.
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: fmt.Sprintf("create-uid-probe-%d", i)}}
		id := fmt.Sprintf("create-uid-probe-%d-%d", time.Now().UnixNano(), i)
		if err := c.Create(apply.WithAuditID(ctx, id), probe); err != nil {
			stop()
			return nil, fmt.Errorf("probe CREATE: %w", err)
		}
		time.Sleep(time.Second)
		events, err := audit.Events(ctx, id)
		if err != nil {
			stop()
			return nil, err
		}
		for _, ev := range events {
			if ev.Stage == apply.StageResponseComplete && ev.Annotations[createuid.AuditAnnotation] == string(probe.UID) && probe.UID != "" {
				_ = c.Delete(ctx, probe)
				return stop, nil
			}
		}
		_ = c.Delete(ctx, probe)
		if time.Now().After(deadline) {
			stop()
			return nil, fmt.Errorf("no CREATE's audit event carried %s within two minutes (last events: %+v)", createuid.AuditAnnotation, events)
		}
	}
}

// statusBarrier is a validating webhook, served by the test process, that refuses while
// closed every write of Argo Rollouts to a Rollout of one namespace whose status names the
// canary at heldWeight. Argo Rollouts writes the weighted service first and its status after:
// with the status refused, the cluster holds the torn state a crash between the two leaves.
type statusBarrier struct {
	heldWeight int64
	closed     atomic.Bool
	refused    atomic.Int64
}

func startStatusBarrier(t *testing.T, ns string, heldWeight int64) *statusBarrier {
	t.Helper()
	b := &statusBarrier{heldWeight: heldWeight}
	b.closed.Store(true)
	gw := kindGateway(t)
	pair, caPEM := selfSigned(t, gw)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(b.serve),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })

	c := newClient(t)
	url := fmt.Sprintf("https://%s:%d/validate", gw, ln.Addr().(*net.TCPAddr).Port)
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "status-barrier-" + ns},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:         "status-barrier.kindtest.getloopscale.com",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups: []string{"argoproj.io"}, APIVersions: []string{"v1alpha1"}, Resources: []string{"rollouts", "rollouts/status"},
				},
			}},
			NamespaceSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](10),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := c.Create(context.Background(), cfg); err != nil {
		t.Fatalf("status barrier configuration: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cfg) })
	return b
}

func (b *statusBarrier) serve(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "bad review", http.StatusBadRequest)
		return
	}
	resp := &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}
	var obj struct {
		Status struct {
			Canary struct {
				Weights struct {
					Canary struct {
						Weight int64 `json:"weight"`
					} `json:"canary"`
				} `json:"weights"`
			} `json:"canary"`
		} `json:"status"`
	}
	if b.closed.Load() && strings.Contains(review.Request.UserInfo.Username, "argo-rollouts") &&
		json.Unmarshal(review.Request.Object.Raw, &obj) == nil && obj.Status.Canary.Weights.Canary.Weight == b.heldWeight {
		b.refused.Add(1)
		resp.Allowed = false
		resp.Result = &metav1.Status{Message: "held by the test: the status of this step is not written yet", Code: http.StatusConflict}
	}
	review.Response, review.Request = resp, nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

// writerBarrier is a validating webhook, served by the test process, that refuses while
// closed every UPDATE of an autoscaler (HPA or ScaledObject, status included) of one
// namespace by anyone but the tests' own identity, unless the object is being deleted (a
// finalizer goes on). KEDA and the HPA controller then write nothing the handoff reads
// between its read and its write: the only conflicts a run sees are those the test injects.
type writerBarrier struct {
	closed  atomic.Bool
	refused atomic.Int64
}

func startWriterBarrier(t *testing.T, ns string) *writerBarrier {
	t.Helper()
	b := &writerBarrier{}
	gw := kindGateway(t)
	pair, caPEM := selfSigned(t, gw)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(b.serve),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	c := newClient(t)
	url := fmt.Sprintf("https://%s:%d/validate", gw, ln.Addr().(*net.TCPAddr).Port)
	rule := func(group, version string, resources ...string) admissionregistrationv1.RuleWithOperations {
		return admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{group}, APIVersions: []string{version}, Resources: resources},
		}
	}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "writer-barrier-" + ns},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:         "writer-barrier.kindtest.getloopscale.com",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules: []admissionregistrationv1.RuleWithOperations{
				rule("keda.sh", "*", "scaledobjects", "scaledobjects/status"),
				rule("autoscaling", "*", "horizontalpodautoscalers", "horizontalpodautoscalers/status"),
			},
			NamespaceSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](10),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := c.Create(context.Background(), cfg); err != nil {
		t.Fatalf("writer barrier configuration: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cfg) })
	return b
}

func (b *writerBarrier) serve(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "bad review", http.StatusBadRequest)
		return
	}
	resp := &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}
	var old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	deleting := json.Unmarshal(review.Request.OldObject.Raw, &old) == nil && old.Metadata.DeletionTimestamp != nil
	if b.closed.Load() && review.Request.UserInfo.Username != operatorIdentity && !deleting {
		b.refused.Add(1)
		resp.Allowed = false
		resp.Result = &metav1.Status{Message: "held by the test: autoscalers are written by the handoff alone", Code: http.StatusConflict}
	}
	review.Response, review.Request = resp, nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}
