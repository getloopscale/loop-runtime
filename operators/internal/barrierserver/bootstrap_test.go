// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrierserver_test

import (
	"context"
	"fmt"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/apiserver/pkg/authentication/user"
	celenvironment "k8s.io/apiserver/pkg/cel/environment"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
)

// write is one request the API server admits, and the namespace it is in.
type write struct {
	user      string
	op        admission.Operation
	resource  schema.GroupVersionResource
	sub       string
	kind      schema.GroupVersionKind
	namespace string
	// nsLabels are the labels of the namespace, as the API server's cache shows them.
	nsLabels map[string]string
	obj      runtime.Object
	// old is the object before an UPDATE; nil is obj.
	old runtime.Object
}

func (w write) String() string {
	return fmt.Sprintf("%s %s %s/%s in %s", w.user, w.op, w.resource.Resource, w.sub, w.namespace)
}

// sentTo says which webhook of regs the API server calls for w, or "" for none. It decides as
// the API server does: the rules, the namespace selector on the namespace's labels, the object
// selector, and the match conditions.
func sentTo(t *testing.T, regs []admissionregistrationv1.ValidatingWebhookConfiguration, w write) string {
	t.Helper()
	compiler := cel.NewConditionCompiler(celenvironment.MustBaseEnvSet(celenvironment.DefaultCompatibilityVersion()))
	var old runtime.Object
	if w.op == admission.Update {
		old = w.old
		if old == nil {
			old = w.obj
		}
	}
	attr := admission.NewAttributesRecord(w.obj, old, w.kind, w.namespace, "x", w.resource, w.sub, w.op, nil, false, &user.DefaultInfo{Name: w.user})
	objLabels := labels.Set{}
	if m, ok := w.obj.(metav1.Object); ok {
		objLabels = m.GetLabels()
	}
	nsLabels := labels.Set{corev1.LabelMetadataName: w.namespace}
	for k, v := range w.nsLabels {
		nsLabels[k] = v
	}
	for _, reg := range regs {
		for i := range reg.Webhooks {
			h := reg.Webhooks[i]
			matched := false
			for _, r := range h.Rules {
				m := rules.Matcher{Rule: r, Attr: attr}
				matched = matched || m.Matches()
			}
			if !matched {
				continue
			}
			if h.NamespaceSelector != nil {
				sel, err := metav1.LabelSelectorAsSelector(h.NamespaceSelector)
				if err != nil {
					t.Fatal(err)
				}
				if !sel.Matches(nsLabels) {
					continue
				}
			}
			if h.ObjectSelector != nil {
				sel, err := metav1.LabelSelectorAsSelector(h.ObjectSelector)
				if err != nil {
					t.Fatal(err)
				}
				if !sel.Matches(objLabels) {
					continue
				}
			}
			accessor := webhook.NewValidatingWebhookAccessor(h.Name, reg.Name, &h)
			res := accessor.GetCompiledMatcher(compiler).Match(context.Background(), &admission.VersionedAttributes{Attributes: attr, VersionedKind: w.kind, VersionedObject: w.obj, VersionedOldObject: old}, nil, nil)
			if res.Error != nil {
				t.Fatalf("%s: evaluate the conditions of %s: %v", w, h.Name, res.Error)
			}
			if res.Matches {
				return h.Name
			}
		}
	}
	return ""
}

// A cell whose barrier is down can bring it back (#1296): no registration of the server is sent
// a write that starting the server's pods, or cert-manager's, or renewing the server's key pair
// needs. Every registration fails closed, so one such write sent to a barrier that is down
// would be refused, and the barrier would never come up again.
func TestRegistrationsLetTheBarrierComeBackWhileItIsDown(t *testing.T) {
	cfg := barrierserver.Config{
		Operator:          "system:serviceaccount:loop-runtime-system:loop-runtime-delivery-operator",
		Controllers:       []string{"system:serviceaccount:cert-manager:cert-manager", "system:serviceaccount:external-secrets:external-secrets"},
		SystemCreators:    barrier.SystemCreators,
		Namespace:         "loop-runtime-system",
		StartupNamespaces: []string{"cert-manager", "cosign-system"},
	}
	regs, err := barrierserver.Registrations(cfg, func(path string) admissionregistrationv1.WebhookClientConfig {
		return admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Namespace: cfg.Namespace, Name: "loop-runtime-barrier", Path: &path}}
	})
	if err != nil {
		t.Fatal(err)
	}
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podKind := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	secrets := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	secretKind := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	sas := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	saKind := schema.GroupVersionKind{Version: "v1", Kind: "ServiceAccount"}
	cms := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cmKind := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	slices := schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
	sliceKind := schema.GroupVersionKind{Group: "discovery.k8s.io", Version: "v1", Kind: "EndpointSlice"}
	leases := schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
	leaseKind := schema.GroupVersionKind{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"}
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metav1.ObjectMeta{Name: "x", Finalizers: []string{"example.com/f"}}}
	secret := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-barrier-tls"}}
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt"}}
	empty := func(kind string) *metav1.PartialObjectMetadata {
		return &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{Kind: kind}, ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	}
	certificates := schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	certificateKind := schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	requests := schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificaterequests"}
	requestKind := schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "CertificateRequest"}
	owned := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-barrier-tls",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "loop-runtime-barrier", UID: "certificate"}}}}
	finalized := pod.DeepCopy()
	finalized.Finalizers = append(finalized.Finalizers, "example.com/g")
	helmRevision := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.admission-policies.v3", Labels: map[string]string{"owner": "helm"}}}
	var startup []write
	// Helm keeps the revisions of the release that installs the barrier in cosign-system: a
	// repair of the barrier creates one there before it changes the Deployment.
	startup = append(startup,
		write{user: "kubernetes-admin", op: admission.Create, resource: secrets, kind: secretKind, namespace: "cosign-system", obj: helmRevision},
		write{user: "kubernetes-admin", op: admission.Update, resource: secrets, kind: secretKind, namespace: "cosign-system", obj: helmRevision})
	for _, ns := range []string{"loop-runtime-system", "cert-manager"} {
		startup = append(startup,
			write{"system:serviceaccount:kube-system:replicaset-controller", admission.Create, pods, "", podKind, ns, nil, pod, nil},
			write{"system:node:node-1", admission.Update, pods, "status", podKind, ns, nil, pod, nil},
			write{"system:kube-scheduler", admission.Create, pods, "binding", schema.GroupVersionKind{Version: "v1", Kind: "Binding"}, ns, nil, empty("Binding"), nil},
			write{"system:serviceaccount:kube-system:endpointslice-controller", admission.Create, slices, "", sliceKind, ns, nil, empty("EndpointSlice"), nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Create, secrets, "", secretKind, ns, nil, secret, nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Update, secrets, "", secretKind, ns, nil, secret, nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Update, leases, "", leaseKind, ns, nil, empty("Lease"), nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Create, leases, "", leaseKind, ns, nil, empty("Lease"), nil},
			write{"kubernetes-admin", admission.Create, certificates, "", certificateKind, ns, nil, empty("Certificate"), nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Create, requests, "", requestKind, ns, nil, empty("CertificateRequest"), nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Create, secrets, "", secretKind, ns, nil, owned, nil},
			write{"system:serviceaccount:cert-manager:cert-manager", admission.Update, secrets, "", secretKind, ns, nil, owned, secret},
			write{"system:serviceaccount:kube-system:replicaset-controller", admission.Update, pods, "", podKind, ns, nil, finalized, pod},
		)
		for _, creator := range barrier.SystemCreators {
			startup = append(startup,
				write{creator, admission.Create, sas, "", saKind, ns, nil, sa, nil},
				write{creator, admission.Create, cms, "", cmKind, ns, nil, cm, nil})
		}
	}
	for _, w := range startup {
		if name := sentTo(t, regs, w); name != "" {
			t.Errorf("%s is sent to %s: while the barrier is down it is refused, and the barrier cannot come back", w, name)
		}
	}
	// The same writes in an environment's namespace marked for cleanup are sent: the matcher
	// above refuses no write for want of matching anything.
	env := map[string]string{barrier.EnvironmentLabel: "shop", barrier.CleanupLabel: "shop"}
	for _, w := range []write{
		{"system:serviceaccount:kube-system:replicaset-controller", admission.Create, pods, "", podKind, "shop-production", env, pod, nil},
		{barrier.SystemCreators[0], admission.Create, sas, "", saKind, "shop-production", env, sa, nil},
	} {
		if sentTo(t, regs, w) == "" {
			t.Errorf("%s is sent to no registration", w)
		}
	}
}
