// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// A namespace created again for cleanup takes no CREATE from anyone, through the registration
// production uses (#1298): the admin's and a delivery agent's are refused, and so is the CREATE
// of a custom resource whose plural is events, which does not expire. Events of either API are
// not sent, and neither is a CREATE in a namespace on the exempt list, marked or not.
func TestCleanupCreatesAreRefusedButEventsAndExemptNamespaces(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cleanup-creates-%d", namespaceSeq.Add(1)),
		Labels: map[string]string{barrier.CleanupLabel: "creates-env"}}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	agent := impersonating(t, "system:serviceaccount:loop-runtime-tenant:delivery-agent")
	for _, w := range []struct {
		who string
		c   client.Client
	}{{"the admin", admin}, {"the delivery agent", agent}} {
		err := w.c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "late"}})
		if err == nil || !strings.Contains(err.Error(), "created again for cleanup only") {
			t.Errorf("%s created a ConfigMap in a namespace created again for cleanup: %v", w.who, err)
		}
	}

	err := installCRD(ctx, apiextensionsv1.CustomResourceDefinitionNames{Plural: "events", Singular: "event", Kind: "TestEvent", ListKind: "TestEventList"},
		widgetVersion("v1", true))
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	custom := &unstructured.Unstructured{}
	custom.SetAPIVersion(widgetGroup + "/v1")
	custom.SetKind("TestEvent")
	custom.SetNamespace(ns.Name)
	custom.SetName("late")
	if err := admin.Create(ctx, custom); err == nil || !strings.Contains(err.Error(), "created again for cleanup only") {
		t.Errorf("the admin created a %s events resource in a namespace created again for cleanup: %v", widgetGroup, err)
	}

	now := time.Now()
	core := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "core"},
		InvolvedObject: corev1.ObjectReference{Kind: "ConfigMap", Namespace: ns.Name, Name: "late"},
		Reason:         "Test", Message: "an event", Type: corev1.EventTypeNormal, Source: corev1.EventSource{Component: "barrier-test"},
		FirstTimestamp: metav1.NewTime(now), LastTimestamp: metav1.NewTime(now), Count: 1}
	if err := admin.Create(ctx, core); err != nil {
		t.Errorf("an Event of the core API was refused in a namespace created again for cleanup: %v", err)
	}
	events := &eventsv1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "events"},
		EventTime: metav1.NewMicroTime(now), ReportingController: "barrier.test/test", ReportingInstance: "barrier-test",
		Action: "Test", Reason: "Test", Type: corev1.EventTypeNormal,
		Regarding: corev1.ObjectReference{Kind: "ConfigMap", Namespace: ns.Name, Name: "late"}}
	if err := admin.Create(ctx, events); err != nil {
		t.Errorf("an Event of events.k8s.io was refused in a namespace created again for cleanup: %v", err)
	}

	exempt := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cleanupExempt, Labels: map[string]string{barrier.CleanupLabel: "exempt-env"}}}
	if err := admin.Create(ctx, exempt); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cleanupExempt, Name: fmt.Sprintf("exempt-%d", namespaceSeq.Add(1))}}); err != nil {
		t.Errorf("a CREATE in a namespace on the exempt list was sent to the cleanup admission: %v", err)
	}
}
