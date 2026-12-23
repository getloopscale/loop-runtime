// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var (
	oldViewMu       sync.Mutex
	oldViewRefusals = map[string][]string{}
)

func countOldViewRefusal(user, namespace string) {
	oldViewMu.Lock()
	defer oldViewMu.Unlock()
	oldViewRefusals[namespace] = append(oldViewRefusals[namespace], user)
}

func oldViewRefusedIn(namespace string) []string {
	oldViewMu.Lock()
	defer oldViewMu.Unlock()
	return slices.Clone(oldViewRefusals[namespace])
}

// A namespace created again for cleanup takes no CREATE, whichever incarnation of its name the
// replica's namespace cache shows (#1298):
//   - the namespace as it is, with CleanupLabel: the registration of the writes in a namespace
//     marked for cleanup sends the CREATE;
//   - the namespace gone before, with EnvironmentLabel: the stale registration sends it. A
//     webhook selector is evaluated on the labels the replica sees, so this test registers the
//     stale registration with its selector narrowed to the namespace by name: what it matches
//     is what the old view matches. Its own handler counts what it refuses.
//
// Both decide on the namespace read from the API server, which carries CleanupLabel.
func TestCleanupWritesAreRefusedWhicheverIncarnationTheCacheShows(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("stale-view-%d", namespaceSeq.Add(1)),
		Labels: map[string]string{barrier.CleanupLabel: "stale-env"}}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	agent := impersonating(t, "system:serviceaccount:loop-runtime-tenant:delivery-agent")
	for _, w := range []struct {
		who  string
		make func(name string) error
	}{
		{"the admin", func(name string) error {
			return admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name}})
		}},
		{"the delivery agent", func(name string) error {
			return agent.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name}})
		}},
	} {
		if err := w.make("new-view"); err == nil || !strings.Contains(err.Error(), "created again for cleanup only") {
			t.Errorf("%s created a ConfigMap in a namespace created again for cleanup, as it is: %v", w.who, err)
		}
	}

	url := cleanupBase + "/cleanup-old-view"
	var stale *admissionregistrationv1.ValidatingWebhook
	for _, h := range barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: cleanupCA}, operatorName) {
		if h.Name == "stale."+barrier.CleanupWebhookName {
			stale = &h
		}
	}
	if stale == nil {
		t.Fatal("no cleanup registration sends the CREATEs of a namespace the cache shows with the environment's label")
	}
	stale.Name = "old-view." + stale.Name
	stale.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: ns.Name}}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "old-view-" + ns.Name},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{*stale}}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), cfg) })
	// The API server picks the registration up asynchronously: until its handler has refused
	// a write, the old view has not been asked.
	i := 0
	waitFor(t, "the old view's registration to be called", func() bool {
		i++
		_ = admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: fmt.Sprintf("probe-%d", i)}})
		return len(oldViewRefusedIn(ns.Name)) > 0
	})
	before := len(oldViewRefusedIn(ns.Name))
	if err := agent.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "old-view"}}); err == nil {
		t.Error("the delivery agent created a ConfigMap in a namespace created again for cleanup")
	}
	got := oldViewRefusedIn(ns.Name)[before:]
	if !slices.Contains(got, "system:serviceaccount:loop-runtime-tenant:delivery-agent") {
		t.Errorf("seeing the namespace gone before, the cleanup admission did not refuse the delivery agent's CREATE: %v", got)
	}
}
