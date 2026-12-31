// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/apiserver/pkg/authentication/user"
	celenvironment "k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

func systemClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(systemCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The root CA publisher creates kube-root-ca.crt in every namespace, naming no owner, so the
// garbage collector never deletes it. A CREATE of it admitted while the environment is open
// can be stored after the namespace is gone, so the barrier keeps it on record until its
// request ends, like a controller's write: the environment does not drain before that, and
// once the environment closes such a CREATE is refused.
func TestSystemCreatorWritesAreFencedInEnvironments(t *testing.T) {
	env := environment(t, "system")
	ctx := context.Background()
	store := &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}
	ca := configMap(env, "kube-root-ca.crt")
	if err := systemClient(t).Create(ctx, ca); err != nil {
		t.Fatalf("the system creator's write in an open environment: %v", err)
	}
	pending := pendingFor(t, env, "kube-root-ca.crt")
	if len(pending) != 1 {
		t.Fatalf("the system creator's CREATE is not on record: %+v", record(t, env).Pending)
	}
	if a := pending[0]; a.Writer != systemCreatorName || a.Verb != barrier.VerbCreate || a.UID != ca.UID {
		t.Fatalf("the system creator's attempt is %+v, want a CREATE of UID %s by %s", a, ca.UID, systemCreatorName)
	}
	if err := store.Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if record(t, env).Drained() {
		t.Fatal("the environment drained with the system creator's CREATE still pending")
	}
	err := systemClient(t).Create(ctx, configMap(env, "late-ca"))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) {
		t.Fatalf("the system creator's write in a closed environment was not refused by the barrier: %v", err)
	}
	ev, ok := barrier.FromRead(pending[0], ca)
	if !ok {
		t.Fatalf("the stored object does not end the system creator's attempt %+v", pending[0])
	}
	if err := store.Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	if !record(t, env).Drained() {
		t.Fatalf("the environment did not drain once the system creator's CREATE ended: %+v", record(t, env).Pending)
	}
}

// Outside the environments a system creator's CREATE passes and is on no record, and in an
// environment the registration sends the barrier only the ServiceAccounts and ConfigMaps the
// system creators make in every namespace: a Secret they create there is on no record either.
func TestSystemCreatorWritesOutsideTheEnvironmentsPass(t *testing.T) {
	ctx := context.Background()
	free := noEnvironment(t, noEnvironmentPrefix)
	if err := systemClient(t).Create(ctx, configMap(free, "kube-root-ca.crt")); err != nil {
		t.Fatalf("the system creator's write outside the environments: %v", err)
	}
	env := environment(t, "system-secret")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "not-a-system-object"}}
	if err := systemClient(t).Create(ctx, secret); err != nil {
		t.Fatalf("the system creator's Secret in an environment: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 0 {
		t.Fatalf("a write the system creators' registration does not select is on record: %+v", pending)
	}
}

// The root CA publisher and the service account controller retry a CREATE that timed out, and
// the second is answered 409 with no object of its own: no read and no DELETE can end it. The
// audit log holds its definite end under the annotation the system creators' webhook gave it.
func TestDuplicateSystemCreateEndsOnTheAuditLog(t *testing.T) {
	env := environment(t, "system-duplicate")
	ctx := context.Background()
	if err := systemClient(t).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "default"}}); err != nil {
		t.Fatal(err)
	}
	err := systemClient(t).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "default"}})
	if !apierrors.IsAlreadyExists(err) {
		t.Fatalf("the second CREATE: %v, want AlreadyExists", err)
	}
	if n := len(pendingFor(t, env, "default")); n != 2 {
		t.Fatalf("%d attempts on record for the ServiceAccount default, want both CREATEs: %+v", n, record(t, env).Pending)
	}
	waitFor(t, "the audit log to hold both requests' ends", func() bool {
		open, err := writer(t, env).ResolvePending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(open) == 0
	})
}

// The system creators' registration selects every namespace: a namespace selector reads the API
// server's namespace cache, which can still hold a namespace of the same name gone before,
// without the environment label, and the CREATE would pass on no record.
func TestSystemWebhookSelectsEveryNamespace(t *testing.T) {
	url := "https://barrier.invalid/barrier"
	hook := barrier.SystemWebhook(admissionregistrationv1.WebhookClientConfig{URL: &url}, barrier.SystemCreators, barrier.ExemptNamespaces("loop-runtime-system"))
	if hook.NamespaceSelector != nil || hook.ObjectSelector != nil {
		t.Fatalf("the system creators' registration selects by labels the API server reads from its cache: namespaces %v, objects %v",
			hook.NamespaceSelector, hook.ObjectSelector)
	}
}

// A user in both Controllers and System would be taken for a controller, whose CREATE that
// adds no dependent passes on no record: a system creator's ServiceAccount would escape the
// fence. The handler refuses that configuration.
func TestHandlerRefusesAUserThatIsBothControllerAndSystem(t *testing.T) {
	_, err := barrier.Handler(barrier.WebhookConfig{
		Writer:      operatorName,
		Controllers: []string{controllerName, systemCreatorName},
		System:      []string{systemCreatorName},
		Record:      &barrier.Store{Client: nil, Namespace: platformNamespace, Exempt: harnessExempt()},
		Namespaces:  struct{ client.Reader }{},
		Environment: func(context.Context, string) (string, bool, error) { return "", false, nil },
	})
	if err == nil || !strings.Contains(err.Error(), systemCreatorName) {
		t.Fatalf("the handler took %s as both a controller and a system creator: %v", systemCreatorName, err)
	}
}

// The system creators' registration leaves out the exempt namespaces, the barrier server's
// among them (#1296): its pods need their namespace's ServiceAccount and CA to start, and while
// the barrier is down a CREATE sent to it is refused. Elsewhere it sends a system creator's
// CREATE of a ServiceAccount and of a ConfigMap, and no one else's. The API server's own rule
// matcher and match conditions decide.
func TestSystemWebhookLeavesOutTheExemptNamespaces(t *testing.T) {
	url := "https://barrier.invalid/barrier"
	exempt := barrier.ExemptNamespaces("loop-runtime-system", "cell-infra")
	hook := barrier.SystemWebhook(admissionregistrationv1.WebhookClientConfig{URL: &url}, barrier.SystemCreators, exempt)
	accessor := webhook.NewValidatingWebhookAccessor("system", "barrier", &hook)
	sent := func(namespace, username string, resource schema.GroupVersionResource, kind schema.GroupVersionKind, obj runtime.Object) bool {
		t.Helper()
		attr := admission.NewAttributesRecord(obj, nil, kind, namespace, "default", resource, "",
			admission.Create, &metav1.CreateOptions{}, false, &user.DefaultInfo{Name: username})
		matched := false
		for _, r := range hook.Rules {
			m := rules.Matcher{Rule: r, Attr: attr}
			matched = matched || m.Matches()
		}
		if !matched {
			return false
		}
		compiler := cel.NewConditionCompiler(celenvironment.MustBaseEnvSet(celenvironment.DefaultCompatibilityVersion()))
		res := accessor.GetCompiledMatcher(compiler).Match(context.Background(), &admission.VersionedAttributes{Attributes: attr, VersionedKind: kind, VersionedObject: obj}, nil, nil)
		if res.Error != nil {
			t.Fatalf("evaluate the conditions: %v", res.Error)
		}
		return res.Matches
	}
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt"}}
	sas, saKind := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}, schema.GroupVersionKind{Version: "v1", Kind: "ServiceAccount"}
	cms, cmKind := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	for _, creator := range barrier.SystemCreators {
		for _, ns := range exempt {
			if sent(ns, creator, sas, saKind, sa) || sent(ns, creator, cms, cmKind, cm) {
				t.Errorf("a CREATE of %s in the exempt namespace %s is sent to the barrier", creator, ns)
			}
		}
		if !sent("shop-production", creator, sas, saKind, sa) || !sent("shop-production", creator, cms, cmKind, cm) {
			t.Errorf("a CREATE of %s in an environment's namespace is not sent to the barrier", creator)
		}
	}
	if sent("shop-production", "system:serviceaccount:shop:app", sas, saKind, sa) {
		t.Error("a CREATE of a user that is no system creator is sent to the barrier")
	}
}
