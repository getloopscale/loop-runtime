// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// The scale guard answers in every App namespace the registry writer creates: each of its
// webhooks selects a namespace by the label the namespace is created with, the one the
// barrier reads (barrier.EnvironmentLabel), so the scale chain can certify a pause or a floor
// there. A namespace without that label is selected by none of them, and a certification
// there fails closed (scalebounds.Chain refuses where the guard does not answer).
func TestTheScaleGuardSelectsEveryDeliveryNamespace(t *testing.T) {
	block := &loopruntimev1.EnvironmentDelivery{Identity: loopruntimev1.EnvironmentIdentity{
		TenantID: "tn-a", ProjectID: "shop", EnvironmentUID: "4b1c9e2a-0d7f-4e3a-9c51-6a2b8d0e7f13"}}
	created := labels.Set(deliveryNamespaceLabels("tn-a", block))
	if created[barrier.EnvironmentLabel] != block.Identity.EnvironmentUID {
		t.Fatalf("the namespace is created with %v, without %s=%s", created, barrier.EnvironmentLabel, block.Identity.EnvironmentUID)
	}
	webhooks := scalebounds.Webhooks(admissionregistrationv1.WebhookClientConfig{})
	if len(webhooks) == 0 {
		t.Fatal("the scale guard registers no webhook")
	}
	unlabelled := labels.Set{LabelDeliveryNamespace: "true"}
	for _, w := range webhooks {
		selector, err := metav1.LabelSelectorAsSelector(w.NamespaceSelector)
		if err != nil {
			t.Fatalf("webhook %s: %v", w.Name, err)
		}
		if !selector.Matches(created) {
			t.Errorf("webhook %s selects %s, not a namespace created with %v", w.Name, selector, created)
		}
		if selector.Matches(unlabelled) {
			t.Errorf("webhook %s selects a namespace without the environment's label", w.Name)
		}
	}
}
