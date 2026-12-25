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

// createsNamespaced tells whether a registration's rules send the CREATE of a ConfigMap.
func createsNamespaced(hook admissionregistrationv1.ValidatingWebhook) bool {
	for _, r := range hook.Rules {
		if slices.Contains(r.Operations, admissionregistrationv1.Create) &&
			(slices.Contains(r.APIGroups, "*") || slices.Contains(r.APIGroups, "")) &&
			(slices.Contains(r.Resources, "*") || slices.Contains(r.Resources, "configmaps")) &&
			(r.Scope == nil || *r.Scope != admissionregistrationv1.ClusterScope) {
			return true
		}
	}
	return false
}

// updatesNamespaced tells whether a registration's rules send an UPDATE of a Deployment
// (resource "deployments") or of its status (resource "deployments/status"): "*" matches every
// resource and no subresource, "*/*" every resource and every subresource.
func updatesNamespaced(hook admissionregistrationv1.ValidatingWebhook, resource string) bool {
	for _, r := range hook.Rules {
		if slices.Contains(r.Operations, admissionregistrationv1.Update) &&
			(slices.Contains(r.APIGroups, "*") || slices.Contains(r.APIGroups, "apps")) &&
			(slices.Contains(r.Resources, resource) || slices.Contains(r.Resources, "*/*") ||
				(!strings.Contains(resource, "/") && slices.Contains(r.Resources, "*"))) &&
			(r.Scope == nil || *r.Scope != admissionregistrationv1.ClusterScope) {
			return true
		}
	}
	return false
}

// selects tells whether a registration's selectors match a namespace whose labels, as the
// replica's namespace cache shows them, are nsLabels. The API server evaluates each
// registration's selector on its own read of that cache (predicates/namespace.Matcher), and a
// cache miss is read from storage first.
func selects(t *testing.T, hook admissionregistrationv1.ValidatingWebhook, nsLabels map[string]string) bool {
	t.Helper()
	if hook.NamespaceSelector == nil {
		return true
	}
	sel, err := metav1.LabelSelectorAsSelector(hook.NamespaceSelector)
	if err != nil {
		t.Fatalf("registration %s: %v", hook.Name, err)
	}
	return sel.Matches(labels.Set(nsLabels))
}

// A namespace created again for cleanup carries CleanupLabel; the one gone before under its
// name carried EnvironmentLabel, or the delivery label only, or no label at all. A replica's
// namespace cache can show any of them, and can move from one to the next between the API
// server's evaluation of one registration and the next (#1298). So one registration, the same
// in every view, sends the CREATE, chosen by no label of the namespace and by no label of the
// object: then no view, and no move between views, leaves the CREATE unsent. No other
// registration sends it, so a CREATE costs one read of the namespace.
func TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows(t *testing.T) {
	url := "https://cleanup.invalid/cleanup"
	hooks := barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url}, "loop-runtime-operator", barrier.ExemptNamespaces("loop-runtime-system"))
	stored := map[string]string{barrier.CleanupLabel: "shop-production"}
	views := []struct {
		name   string
		labels map[string]string
	}{
		{"the old incarnation, an environment's", map[string]string{barrier.EnvironmentLabel: "shop-production"}},
		{"an old incarnation with the delivery label only", map[string]string{"runtime.getloopscale.com/delivery-namespace": "true"}},
		{"an old incarnation with no label", map[string]string{}},
		{"the namespace created again", stored},
		{"both labels", map[string]string{barrier.EnvironmentLabel: "shop-production", barrier.CleanupLabel: "shop-production"}},
		{"a cache miss, read from storage", stored},
	}
	var senders []string
	for _, h := range hooks {
		if createsNamespaced(h) {
			senders = append(senders, h.Name)
		}
	}
	if len(senders) != 1 {
		t.Fatalf("registrations that send namespaced CREATEs: %v, want exactly one", senders)
	}
	h := hooks[slices.IndexFunc(hooks, func(h admissionregistrationv1.ValidatingWebhook) bool { return h.Name == senders[0] })]
	for _, v := range views {
		if !selects(t, h, v.labels) {
			t.Errorf("seeing %s (%v), %s does not send a CREATE", v.name, v.labels, h.Name)
		}
	}
	if h.NamespaceSelector != nil && (len(h.NamespaceSelector.MatchLabels) > 0 || len(h.NamespaceSelector.MatchExpressions) > 0) {
		t.Errorf("%s selects namespaces by %v, which each evaluation reads from the cache", h.Name, h.NamespaceSelector)
	}
	if h.ObjectSelector != nil && (len(h.ObjectSelector.MatchLabels) > 0 || len(h.ObjectSelector.MatchExpressions) > 0) {
		t.Errorf("%s selects objects by %v: an object without the label would not be sent", h.Name, h.ObjectSelector)
	}
	r := h.Rules[0]
	if !slices.Equal(r.APIGroups, []string{"*"}) || !slices.Equal(r.APIVersions, []string{"*"}) || !slices.Equal(r.Resources, []string{"*"}) {
		t.Errorf("%s sends the CREATEs of %v %v %v, want every namespaced resource", h.Name, r.APIGroups, r.APIVersions, r.Resources)
	}
	if h.FailurePolicy == nil || *h.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("%s does not fail closed: %v", h.Name, h.FailurePolicy)
	}
	if h.TimeoutSeconds == nil || *h.TimeoutSeconds > 3 {
		t.Errorf("%s waits %v seconds, want at most 3", h.Name, h.TimeoutSeconds)
	}
}

// An UPDATE that adds a finalizer to an object left under the name of a namespace created again
// for cleanup would hold the namespace controller, which finalizes the namespace only once
// nothing is left in it, and the cleanup would never end (#1323). The objects registration
// selects the cleanup label on the cache, which can show the incarnation gone before, and its
// rule sends no subresource. So the UPDATEs that add a finalizer, through the object or any of
// its subresources, are sent by a registration that reads no label of the namespace, chosen by
// what the UPDATE does: no view of the cache leaves one unsent. The other UPDATEs of an object
// in such a namespace are left to the objects registration, and the other subresource writes
// to none: they create nothing and hold nothing.
func TestCleanupFinalizerAdditionsAreSentWhateverTheCacheShows(t *testing.T) {
	url := "https://cleanup.invalid/cleanup"
	hooks := barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url}, "loop-runtime-operator", barrier.ExemptNamespaces("loop-runtime-system"))
	i := slices.IndexFunc(hooks, func(h admissionregistrationv1.ValidatingWebhook) bool {
		return h.Name == "finalizers."+barrier.CleanupWebhookName
	})
	if i < 0 {
		t.Fatalf("no registration finalizers.%s", barrier.CleanupWebhookName)
	}
	h := hooks[i]
	for _, resource := range []string{"deployments", "deployments/status"} {
		if !updatesNamespaced(h, resource) {
			t.Errorf("%s does not send an UPDATE of %s", h.Name, resource)
		}
	}
	for _, v := range []map[string]string{
		{barrier.EnvironmentLabel: "shop-production"},
		{},
		{barrier.CleanupLabel: "shop-production"},
	} {
		if !selects(t, h, v) {
			t.Errorf("seeing %v, %s does not send an UPDATE", v, h.Name)
		}
	}
	if h.NamespaceSelector != nil && (len(h.NamespaceSelector.MatchLabels) > 0 || len(h.NamespaceSelector.MatchExpressions) > 0) {
		t.Errorf("%s selects namespaces by %v, which each evaluation reads from the cache", h.Name, h.NamespaceSelector)
	}
	if h.ObjectSelector != nil && (len(h.ObjectSelector.MatchLabels) > 0 || len(h.ObjectSelector.MatchExpressions) > 0) {
		t.Errorf("%s selects objects by %v: an object without the label would not be sent", h.Name, h.ObjectSelector)
	}
	conds := map[string]bool{}
	for _, c := range h.MatchConditions {
		conds[c.Name] = true
	}
	if !conds["not-exempt"] || !conds["adds-a-finalizer"] {
		t.Errorf("%s has the conditions %v, want not-exempt and adds-a-finalizer", h.Name, h.MatchConditions)
	}
	if h.FailurePolicy == nil || *h.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("%s does not fail closed: %v", h.Name, h.FailurePolicy)
	}
	if h.TimeoutSeconds == nil || *h.TimeoutSeconds > 3 {
		t.Errorf("%s waits %v seconds, want at most 3", h.Name, h.TimeoutSeconds)
	}
}

// The barrier's server is never sent a CREATE in its own namespace, nor an UPDATE that adds a
// finalizer: its pods would wait for it to be up, and a cell whose barrier is down could not
// bring it back. ExemptNamespaces always holds the server's namespace and the cluster's own,
// and both registrations leave out every namespace in the list they are given.
func TestTheBarrierServersNamespaceIsExempt(t *testing.T) {
	const server, extra = "barrier-server", "cell-infra"
	exempt := barrier.ExemptNamespaces(server, extra)
	for _, ns := range append([]string{server, extra}, barrier.ClusterNamespaces...) {
		if !slices.Contains(exempt, ns) {
			t.Errorf("ExemptNamespaces(%q, %q) = %v, missing %s", server, extra, exempt, ns)
		}
	}
	if slices.Contains(barrier.ExemptNamespaces(""), "") {
		t.Error("ExemptNamespaces holds the empty name")
	}
	if !slices.IsSorted(exempt) || len(slices.Compact(slices.Clone(exempt))) != len(exempt) {
		t.Errorf("ExemptNamespaces = %v, want sorted without repeats", exempt)
	}
	for _, h := range barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{}, "loop-runtime-operator", exempt) {
		if !createsNamespaced(h) && !updatesNamespaced(h, "deployments/status") {
			continue
		}
		var cond string
		for _, c := range h.MatchConditions {
			if c.Name == "not-exempt" {
				cond = c.Expression
			}
		}
		for _, ns := range exempt {
			if !strings.Contains(cond, strconv.Quote(ns)) {
				t.Errorf("%s sends the CREATEs in %s: its condition is %q", h.Name, ns, cond)
			}
		}
	}
}
