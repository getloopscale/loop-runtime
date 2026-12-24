// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var (
	refusalsMu sync.Mutex
	refusals   = map[string][]string{}
)

// countRefusal records the cleanup admission's refusals, by namespace.
func countRefusal(user, namespace string) {
	refusalsMu.Lock()
	defer refusalsMu.Unlock()
	refusals[namespace] = append(refusals[namespace], user)
}

func refusedIn(namespace string) []string {
	refusalsMu.Lock()
	defer refusalsMu.Unlock()
	return slices.Clone(refusals[namespace])
}

func impersonating(t *testing.T, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(adminCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The controllers that create in every new namespace are refused in one marked for cleanup
// and only there, each refusal reported: the cleanup admission decides on the namespace as it
// reads it from the API server, so a normal namespace keeps its ServiceAccount and CA.
func TestSystemCreatorsAreRefusedOnlyInANamespaceMarkedForCleanup(t *testing.T) {
	ctx := context.Background()
	normal := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("system-normal-%d", namespaceSeq.Add(1))}}
	marked := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("system-marked-%d", namespaceSeq.Add(1)),
		Labels: map[string]string{barrier.CleanupLabel: "system-env"}}}
	for _, ns := range []*corev1.Namespace{normal, marked} {
		if err := admin.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
	}
	for i, user := range barrier.SystemCreators {
		c := impersonating(t, user)
		sa := func(ns string) *corev1.ServiceAccount {
			return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("default-%d", i)}}
		}
		ca := func(ns string) *corev1.ConfigMap {
			return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("kube-root-ca-%d", i)}}
		}
		if err := c.Create(ctx, sa(normal.Name)); err != nil {
			t.Errorf("%s could not create a ServiceAccount in a new namespace: %v", user, err)
		}
		if err := c.Create(ctx, ca(normal.Name)); err != nil {
			t.Errorf("%s could not create a ConfigMap in a new namespace: %v", user, err)
		}
		for _, obj := range []client.Object{sa(marked.Name), ca(marked.Name)} {
			err := c.Create(ctx, obj)
			if err == nil || !strings.Contains(err.Error(), "created again for cleanup only") {
				t.Errorf("%s created %T in a namespace marked for cleanup: %v", user, obj, err)
			}
		}
	}
	got := refusedIn(marked.Name)
	for _, user := range barrier.SystemCreators {
		if n := len(slices.DeleteFunc(slices.Clone(got), func(u string) bool { return u != user })); n < 2 {
			t.Errorf("the refusals of %s in the namespace marked for cleanup were reported %d times, want 2: %v", user, n, got)
		}
	}
	if len(refusedIn(normal.Name)) != 0 {
		t.Errorf("refusals reported in a normal namespace: %v", refusedIn(normal.Name))
	}
}

// CleanupLabel is set only by the operator's CREATE: an update never adds it to a namespace,
// nor removes it from one, so no namespace is marked for cleanup that was not created so.
func TestCleanupLabelIsNeverAddedOrRemoved(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("label-added-%d", namespaceSeq.Add(1))}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels = map[string]string{barrier.CleanupLabel: "label-env"}
	if err := admin.Update(ctx, ns); err == nil || !strings.Contains(err.Error(), "set only when the operator creates") {
		t.Errorf("the cleanup label was added to a namespace: %v", err)
	}
	marked := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("label-removed-%d", namespaceSeq.Add(1)),
		Labels: map[string]string{barrier.CleanupLabel: "label-env"}}}
	if err := admin.Create(ctx, marked); err != nil {
		t.Fatal(err)
	}
	marked.Labels = map[string]string{"other": "label"}
	if err := admin.Update(ctx, marked); err == nil || !strings.Contains(err.Error(), "never changes") {
		t.Errorf("the cleanup label was removed from a namespace: %v", err)
	}
}

// A write whose namespace the cleanup admission cannot read is refused: the admission fails
// closed, and the system creators try again.
func TestWriteIsRefusedWhenItsNamespaceCannotBeRead(t *testing.T) {
	a := barrier.CleanupAdmission{Operator: operatorName, Record: adminStore(), Namespaces: unreachable{}}
	got := a.Decide(context.Background(), &admissionv1.AdmissionRequest{
		UID: "write", Operation: admissionv1.Create, Namespace: "any", Name: "default",
		Resource: metav1.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
		UserInfo: authenticationv1.UserInfo{Username: barrier.SystemCreators[0]},
	})
	if got.Allowed || !strings.Contains(got.Result.Message, "the API server is unreachable") {
		t.Fatalf("a write whose namespace could not be read: allowed %v, %v", got.Allowed, got.Result)
	}
}

// A write in a namespace is decided on the namespace the reader returns, whatever the request
// or the registration that sent it says: a reader that returns the namespace marked refuses it,
// and one that returns it unmarked admits it.
func TestWritesAreDecidedOnTheNamespaceTheReaderReturns(t *testing.T) {
	req := &admissionv1.AdmissionRequest{
		UID: "write", Operation: admissionv1.Create, Namespace: "shop-production-b", Name: "kube-root-ca.crt",
		Resource: metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
		UserInfo: authenticationv1.UserInfo{Username: barrier.SystemCreators[1]},
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		allow  bool
	}{
		{"marked for cleanup", map[string]string{barrier.CleanupLabel: "shop-production"}, false},
		{"not marked", map[string]string{"other": "label"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: req.Namespace, Labels: tc.labels}}
			a := barrier.CleanupAdmission{Operator: operatorName, Record: adminStore(), Namespaces: returning{ns}}
			if got := a.Decide(context.Background(), req); got.Allowed != tc.allow {
				t.Fatalf("a system creator's CREATE in a namespace the reader returns %s: allowed %v, want %v (%v)", tc.name, got.Allowed, tc.allow, got.Result)
			}
		})
	}
}

// returning is a reader that returns one namespace.
type returning struct{ ns *corev1.Namespace }

func (r returning) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if key.Name != r.ns.Name {
		return fmt.Errorf("namespace %s is not %s", key.Name, r.ns.Name)
	}
	r.ns.DeepCopyInto(obj.(*corev1.Namespace))
	return nil
}

func (returning) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("not listed")
}

// unreachable is a reader of an API server that does not answer.
type unreachable struct{}

func (unreachable) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("the API server is unreachable")
}

func (unreachable) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("the API server is unreachable")
}
