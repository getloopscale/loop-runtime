// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// sendsCreate tells whether a registration sends the API server's CREATE of a ConfigMap by
// user to its webhook in a namespace whose labels, as the replica's namespace cache shows
// them, are nsLabels. A match condition that names users holds only for a user it names, and
// the one that leaves Events out holds for a ConfigMap; the cleanup registrations have no
// other kind. The selector is evaluated on the labels the replica sees: that is what the API
// server does (predicates/namespace.Matcher), and a cache miss is read from storage first.
func sendsCreate(t *testing.T, hook admissionregistrationv1.ValidatingWebhook, user string, nsLabels map[string]string) bool {
	t.Helper()
	for _, c := range hook.MatchConditions {
		switch {
		case c.Expression == "request.resource.resource != 'events'":
			// A ConfigMap is not an Event.
		case strings.Contains(c.Expression, "request.userInfo.username"):
			if !strings.Contains(c.Expression, strconv.Quote(user)) {
				return false
			}
		default:
			t.Fatalf("registration %s: match condition %q is neither about the user nor about Events", hook.Name, c.Expression)
		}
	}
	ruled := false
	for _, r := range hook.Rules {
		if slices.Contains(r.Operations, admissionregistrationv1.Create) &&
			(slices.Contains(r.APIGroups, "*") || slices.Contains(r.APIGroups, "")) &&
			(slices.Contains(r.Resources, "*") || slices.Contains(r.Resources, "configmaps")) &&
			(r.Scope == nil || *r.Scope != admissionregistrationv1.ClusterScope) {
			ruled = true
		}
	}
	if !ruled {
		return false
	}
	if hook.NamespaceSelector == nil {
		return true
	}
	sel, err := metav1.LabelSelectorAsSelector(hook.NamespaceSelector)
	if err != nil {
		t.Fatalf("registration %s: %v", hook.Name, err)
	}
	return sel.Matches(labels.Set(nsLabels))
}

// A namespace created again for cleanup carries CleanupLabel, and the one gone before under
// its name carried EnvironmentLabel. A replica's namespace cache can show either, and the
// cleanup admission decides a write on the namespace read from the API server, so every view
// must send it a CREATE in the name: the old incarnation (the environment's label), the new
// one (the cleanup label), both (never written, still covered), and none, which is a cache
// miss: the API server reads the namespace from storage, and finds the new one.
func TestCleanupAdmissionIsSentACreateWhateverTheCacheShows(t *testing.T) {
	url := "https://cleanup.invalid/cleanup"
	hooks := barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url}, "loop-runtime-operator")
	stored := map[string]string{barrier.CleanupLabel: "shop-production"}
	views := []struct {
		name   string
		labels map[string]string
	}{
		{"the old incarnation", map[string]string{barrier.EnvironmentLabel: "shop-production"}},
		{"the namespace created again", stored},
		{"both labels", map[string]string{barrier.EnvironmentLabel: "shop-production", barrier.CleanupLabel: "shop-production"}},
		{"a cache miss, read from storage", stored},
	}
	for _, v := range views {
		sent := false
		for _, h := range hooks {
			sent = sent || sendsCreate(t, h, "kubernetes-admin", v.labels)
		}
		if !sent {
			t.Errorf("seeing %s (%v), no cleanup registration sends a CREATE of a ConfigMap", v.name, v.labels)
		}
	}
}
