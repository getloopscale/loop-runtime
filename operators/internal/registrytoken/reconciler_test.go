// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testSecretName = "tenant-registry-token"

type reconcileFixture struct {
	client   client.Client
	sts      *fakeSTS
	registry *fakeECR
	now      time.Time
	r        *Reconciler
}

func newReconcileFixture(t *testing.T, objects ...client.Object) *reconcileFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	f := &reconcileFixture{now: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)}
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	f.sts = &fakeSTS{}
	f.registry = &fakeECR{password: "first", endpoint: "https://localhost:9597", lifetime: 12 * time.Hour, now: func() time.Time { return f.now }}
	f.r = &Reconciler{
		Client:       f.client,
		Minter:       newTestMinter(f.sts, f.registry),
		SecretName:   testSecretName,
		RegistryHost: "172.29.0.1:9597",
		Now:          func() time.Time { return f.now },
	}
	return f
}

func (f *reconcileFixture) reconcile(t *testing.T, namespace string) (reconcile.Result, error) {
	t.Helper()
	return f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: namespace}})
}

func (f *reconcileFixture) secret(t *testing.T, namespace string) *corev1.Secret {
	t.Helper()
	var s corev1.Secret
	err := f.client.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: testSecretName}, &s)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("get secret: %v", err)
	}
	return &s
}

func tenantNamespace(name, tenant string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		LabelImageSignatureInclude: "true",
		LabelTenant:                tenant,
	}}}
}

func passwordIn(t *testing.T, s *corev1.Secret) string {
	t.Helper()
	var config struct {
		Auths map[string]struct {
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(s.Data[corev1.DockerConfigJsonKey], &config); err != nil {
		t.Fatalf("dockerconfigjson: %v", err)
	}
	return config.Auths["172.29.0.1:9597"].Password
}

// An opted-in tenant namespace gets its own token, minted under its tenant's policy, and
// the reconcile comes back when the token is due for renewal.
func TestReconcile_CreatesTheTenantsTokenInItsNamespace(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))

	result, err := f.reconcile(t, "tn-a-staging")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter != 6*time.Hour {
		t.Errorf("RequeueAfter = %v, want 6h", result.RequeueAfter)
	}
	s := f.secret(t, "tn-a-staging")
	if s == nil {
		t.Fatal("no tenant-registry-token Secret in the tenant namespace")
	}
	if s.Type != corev1.SecretTypeDockerConfigJson || passwordIn(t, s) != "first" {
		t.Errorf("secret type %q password %q, want a docker config with the minted token", s.Type, passwordIn(t, s))
	}
	if s.Labels[LabelManagedBy] != ManagerName || s.Labels[LabelTenant] != "tn-a" {
		t.Errorf("secret labels = %v, want managed by the minter for tn-a", s.Labels)
	}
	wantPolicy, _ := stagingScope().SessionPolicy("tn-a")
	if len(f.sts.calls) != 1 || *f.sts.calls[0].Policy != wantPolicy {
		t.Errorf("STS calls = %d, want one with tn-a's session policy", len(f.sts.calls))
	}
}

func TestReconcile_LeavesAFreshTokenAlone(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))
	if _, err := f.reconcile(t, "tn-a-staging"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Hour)

	result, err := f.reconcile(t, "tn-a-staging")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(f.sts.calls) != 1 {
		t.Errorf("STS called %d times, want no new mint before the refresh time", len(f.sts.calls))
	}
	if result.RequeueAfter != 4*time.Hour {
		t.Errorf("RequeueAfter = %v, want the 4h left until the refresh time", result.RequeueAfter)
	}
}

func TestReconcile_RefreshesATokenThatIsDue(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))
	if _, err := f.reconcile(t, "tn-a-staging"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(6*time.Hour + time.Second)
	f.registry.password = "second"

	result, err := f.reconcile(t, "tn-a-staging")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := passwordIn(t, f.secret(t, "tn-a-staging")); got != "second" {
		t.Errorf("password after refresh = %q, want the new token", got)
	}
	if result.RequeueAfter != 6*time.Hour {
		t.Errorf("RequeueAfter = %v, want 6h", result.RequeueAfter)
	}
}

// A token minted for one tenant never serves another: a namespace whose tenant label changed
// gets a new token at once, not at the next refresh.
func TestReconcile_RemintsWhenTheNamespaceChangesTenant(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("shared", "tn-a"))
	if _, err := f.reconcile(t, "shared"); err != nil {
		t.Fatal(err)
	}
	var ns corev1.Namespace
	if err := f.client.Get(context.Background(), types.NamespacedName{Name: "shared"}, &ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels[LabelTenant] = "tn-b"
	if err := f.client.Update(context.Background(), &ns); err != nil {
		t.Fatal(err)
	}

	if _, err := f.reconcile(t, "shared"); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(f.sts.calls) != 2 {
		t.Fatalf("STS called %d times, want a second mint for tn-b", len(f.sts.calls))
	}
	wantPolicy, _ := stagingScope().SessionPolicy("tn-b")
	if *f.sts.calls[1].Policy != wantPolicy {
		t.Error("the second mint did not use tn-b's session policy")
	}
	if got := f.secret(t, "shared").Labels[LabelTenant]; got != "tn-b" {
		t.Errorf("secret tenant label = %q, want tn-b", got)
	}
}

func TestReconcile_IgnoresNamespacesWithoutOptIn(t *testing.T) {
	notIncluded := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Labels: map[string]string{LabelTenant: "tn-a"}}}
	noTenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "platform", Labels: map[string]string{LabelImageSignatureInclude: "true"}}}
	f := newReconcileFixture(t, notIncluded, noTenant)

	for _, name := range []string{"kube-system", "platform", "does-not-exist"} {
		result, err := f.reconcile(t, name)
		if err != nil {
			t.Errorf("%s: Reconcile: %v", name, err)
		}
		if result.RequeueAfter != 0 {
			t.Errorf("%s: RequeueAfter = %v, want none", name, result.RequeueAfter)
		}
		if f.secret(t, name) != nil {
			t.Errorf("%s: a token was written into a namespace that did not opt in", name)
		}
	}
	if len(f.sts.calls) != 0 {
		t.Errorf("STS called %d times for namespaces without opt-in", len(f.sts.calls))
	}
}

// A namespace that leaves the policy keeps no tenant credential behind.
func TestReconcile_RemovesTheTokenWhenTheNamespaceOptsOut(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))
	if _, err := f.reconcile(t, "tn-a-staging"); err != nil {
		t.Fatal(err)
	}
	if f.secret(t, "tn-a-staging") == nil {
		t.Fatal("no token was minted while the namespace was opted in")
	}
	var ns corev1.Namespace
	if err := f.client.Get(context.Background(), types.NamespacedName{Name: "tn-a-staging"}, &ns); err != nil {
		t.Fatal(err)
	}
	delete(ns.Labels, LabelImageSignatureInclude)
	if err := f.client.Update(context.Background(), &ns); err != nil {
		t.Fatal(err)
	}

	if _, err := f.reconcile(t, "tn-a-staging"); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if f.secret(t, "tn-a-staging") != nil {
		t.Error("the token outlived the namespace's opt-in")
	}
}

// A Secret of the same name the minter did not write is someone else's; overwriting it could
// destroy a credential, so the reconcile fails and leaves it untouched.
func TestReconcile_DoesNotOverwriteASecretItDoesNotManage(t *testing.T) {
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tn-a-staging", Name: testSecretName},
		Data:       map[string][]byte{"owner": []byte("someone-else")},
	}
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"), foreign)

	_, err := f.reconcile(t, "tn-a-staging")
	if !errors.Is(err, ErrSecretNotManaged) {
		t.Errorf("error = %v, want ErrSecretNotManaged", err)
	}
	if got := string(f.secret(t, "tn-a-staging").Data["owner"]); got != "someone-else" {
		t.Error("the minter overwrote a Secret it does not manage")
	}
	if len(f.sts.calls) != 0 {
		t.Error("a token was minted for a namespace it cannot write")
	}
}

func TestReconcile_RefusesAnInvalidTenantLabelWithoutRetrying(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("evil", "tn-a_b"))

	_, err := f.reconcile(t, "evil")
	if !errors.Is(err, ErrInvalidTenant) || !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("error = %v, want a terminal ErrInvalidTenant", err)
	}
	if len(f.sts.calls) != 0 || f.secret(t, "evil") != nil {
		t.Error("a token was minted for an invalid tenant label")
	}
}

// AWS failing is transient: the error goes back to controller-runtime, which requeues with
// exponential backoff, and no half-written Secret is left.
func TestReconcile_ReturnsAWSErrorsForBackoff(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))
	f.sts.err = errors.New("throttled")

	_, err := f.reconcile(t, "tn-a-staging")
	if err == nil || errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("error = %v, want a retryable error", err)
	}
	if f.secret(t, "tn-a-staging") != nil {
		t.Error("a Secret was written without a token")
	}
}

func TestReconcile_ErrorsNeverCarryTheToken(t *testing.T) {
	f := newReconcileFixture(t, tenantNamespace("tn-a-staging", "tn-a"))
	f.registry.password = "do-not-log-me"
	f.registry.endpoint = ""

	_, err := f.reconcile(t, "tn-a-staging")
	if err == nil {
		t.Fatal("a malformed ECR answer was accepted")
	}
	if strings.Contains(err.Error(), "do-not-log-me") || strings.Contains(err.Error(), "QVdTOmRvLW5vdC1sb2ctbWU=") {
		t.Errorf("error %q carries the token", err)
	}
}
