// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// The operator's events pass the barrier's write fence as production registers it
// (barrier.Webhooks) with no attempt in their field manager, as controller-runtime's recorder
// writes them, in the core group and in events.k8s.io, created and patched. Any other write of
// the operator without an attempt, in the same namespace, is still refused. The harness's own
// registration fences ConfigMaps, widgets and RoleBindings only, so the refusal is shown on a
// Secret, which only production's registration sends to the handler.
func TestTheOperatorsEventsPassTheFence(t *testing.T) {
	env := environment(t, "fence-events")
	ctx := context.Background()
	fence := barrier.Webhooks(barrierClient, []string{operatorName}, platformNamespace)[0]
	if fence.Name != barrier.WebhookName {
		t.Fatalf("the first registration of barrier.Webhooks is %s; want the write fence %s", fence.Name, barrier.WebhookName)
	}
	// Narrowed to this test's namespace: the API server is shared with every other test.
	fence.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: env}}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: fixturePrefix() + "fence-events"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{fence},
	}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Delete(context.Background(), cfg); err != nil {
			t.Errorf("remove the fence: %v", err)
		}
	})
	op := operatorClient(t)
	const manager = client.FieldOwner("loop-runtime-cell-operator")

	// The API server picks the registration up asynchronously: a Secret without an attempt is
	// refused once it does.
	deadline := time.Now().Add(time.Minute)
	for i := 0; ; i++ {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: fmt.Sprintf("unattempted-%d", i)}}
		err := op.Create(ctx, s, manager)
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName) && strings.Contains(err.Error(), "field manager") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a Secret the operator writes without an attempt was not refused by the fence within a minute (last answer: %v)", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	now := metav1.NewMicroTime(time.Now())
	regarding := corev1.ObjectReference{Kind: "ConfigMap", APIVersion: "v1", Namespace: env, Name: "subject"}
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "subject.refused"},
		EventTime:  now, ReportingController: "loop-runtime-cell-operator", ReportingInstance: "loop-runtime-cell-operator-0",
		Action: "Reconcile", Reason: "Refused", Type: corev1.EventTypeWarning, Regarding: regarding, Note: "refused",
	}
	if err := op.Create(ctx, event, manager); err != nil {
		t.Fatalf("the operator's events.k8s.io event without an attempt: %v; want it to pass the fence", err)
	}
	patch := client.MergeFrom(event.DeepCopy())
	event.Series = &eventsv1.EventSeries{Count: 2, LastObservedTime: now}
	if err := op.Patch(ctx, event, patch, manager); err != nil {
		t.Fatalf("the operator's patch of its event into a series: %v; want it to pass the fence", err)
	}
	core := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: env, Name: "subject.refused-core"},
		InvolvedObject: regarding, Reason: "Refused", Message: "refused", Type: corev1.EventTypeWarning,
		Source: corev1.EventSource{Component: "loop-runtime-cell-operator"},
	}
	if err := op.Create(ctx, core, manager); err != nil {
		t.Fatalf("the operator's core event without an attempt: %v; want it to pass the fence", err)
	}

	// The exception is the events alone: a Secret and a ConfigMap of the operator without an
	// attempt, in the same namespace and after them, are refused.
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "after-the-events"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "after-the-events"}},
	} {
		err := op.Create(ctx, obj, manager)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) || !strings.Contains(err.Error(), "field manager") {
			t.Errorf("a %T the operator writes without an attempt after its events: %v; want the fence to refuse it", obj, err)
		}
	}
}
