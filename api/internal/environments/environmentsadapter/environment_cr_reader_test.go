// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentsadapter

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// crName is the Environment CR name the tenant operator creates for the triple.
func crName(t *testing.T, tenant, project, env string) string {
	t.Helper()
	name, err := naming.EnvironmentCRName(tenant, project, env)
	if err != nil {
		t.Fatalf("EnvironmentCRName: %v", err)
	}
	return name
}

// makeReadyEnvCR builds a fake Environment CR of (tenant, project, env), under the name
// pkg/naming composes for it, with status.phase=Active.
func makeReadyEnvCR(t *testing.T, tenant, project, env, namespace string) *unstructured.Unstructured {
	t.Helper()
	return readyEnvCRNamed(crName(t, tenant, project, env), tenant, project, env, namespace)
}

// readyEnvCRNamed builds an Active Environment CR of (tenant, project, env) under name.
func readyEnvCRNamed(name, tenant, project, env, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "runtime.getloopscale.com/v1",
			"kind":       "Environment",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"tenantRef":   map[string]interface{}{"name": tenant},
				"project":     project,
				"environment": env,
			},
			"status": map[string]interface{}{
				"phase": "Active",
			},
		},
	}
}

// envCRGvrToListKind is the minimum schema mapping needed by the fake
// dynamic client for Environment CR queries.
func envCRGvrToListKind() map[schema.GroupVersionResource]string {
	return map[schema.GroupVersionResource]string{
		environmentCRGVR: "EnvironmentList",
	}
}

// TestEnvironmentCRReader_IsReady_UsesCanonicalNamespace asserts the
// canonical 3-segment CR-name path: IsReady looks for
// `<tenant>-<project>-<env>` when project is non-empty.
func TestEnvironmentCRReader_IsReady_UsesCanonicalNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	// Pre-create the canonical CR. The fake client returns it when
	// the lookup name matches.
	canonical := makeReadyEnvCR(t, "tn-x", "web", "staging", "loop-runtime-system")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme, envCRGvrToListKind(), canonical,
	)
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	ready, err := r.IsReady(context.Background(), "tn-x", "web", "staging")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ready {
		t.Errorf("expected ready=true for canonical (tn-x, web, staging) CR with phase=Active")
	}

	// Sanity: the SAME env name under a different project must NOT match.
	other, err := r.IsReady(context.Background(), "tn-x", "api", "staging")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if other {
		t.Errorf("expected ready=false for (tn-x, api, staging) — CR does not exist")
	}
}

// The reader looks up the CR by naming.EnvironmentCRName, so the CR of
// (shop-staging, validate) does not answer for (shop, staging-validate)
// (getloopscale/loop-runtime#1387).
func TestEnvironmentCRReader_IsReady_DoesNotReadTheCROfAProjectSplitAtAnotherHyphen(t *testing.T) {
	scheme := runtime.NewScheme()
	other := makeReadyEnvCR(t, "tn-x", "shop-staging", "validate", "loop-runtime-system")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, envCRGvrToListKind(), other)
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	ready, err := r.IsReady(context.Background(), "tn-x", "shop", "staging-validate")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ready {
		t.Errorf("(shop, staging-validate) read the Active CR of (shop-staging, validate)")
	}
}

// An Active CR under the composed name that holds another (tenant, project, environment)
// is not this environment's: the tenant controller refuses to adopt it, so it never
// becomes ready for this one (#1387).
func TestEnvironmentCRReader_IsReady_DoesNotTakeTheCROfAnotherEnvironmentUnderItsName(t *testing.T) {
	scheme := runtime.NewScheme()
	foreign := readyEnvCRNamed(crName(t, "tn-x", "shop", "staging-validate"), "tn-x", "shop-staging", "validate", "loop-runtime-system")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, envCRGvrToListKind(), foreign)
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	ready, err := r.IsReady(context.Background(), "tn-x", "shop", "staging-validate")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ready {
		t.Error("(shop, staging-validate) took as its own an Active CR that holds (shop-staging, validate)")
	}
}

// An empty project has no Environment CR: the operator never writes one without a
// project, so the lookup is refused instead of guessing a name.
func TestEnvironmentCRReader_IsReady_RefusesAnEmptyProject(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, envCRGvrToListKind())
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	if _, err := r.IsReady(context.Background(), "tn-x", "", "production"); err == nil {
		t.Error("IsReady with an empty project = nil error, want an error")
	}
}

// TestEnvironmentCRReader_IsReady_AbsentCRReturnsNotReadyNoError asserts
// that a missing CR is the operator-still-reconciling case, not an
// error condition. Caller's poll loop continues until timeout.
func TestEnvironmentCRReader_IsReady_AbsentCRReturnsNotReadyNoError(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme, envCRGvrToListKind(),
		// No objects — CR absent.
	)
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	ready, err := r.IsReady(context.Background(), "tn-x", "web", "missing")
	if err != nil {
		t.Errorf("absent CR should NOT surface as error, got %v", err)
	}
	if ready {
		t.Errorf("expected ready=false for absent CR, got true")
	}
}

// TestEnvironmentCRReader_IsReady_RejectsEmptyTenantOrEnv asserts the
// defensive guard against silently passing zero-value lookups.
func TestEnvironmentCRReader_IsReady_RejectsEmptyTenantOrEnv(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme, envCRGvrToListKind(),
	)
	r := NewEnvironmentCRReader(client, "loop-runtime-system")

	if _, err := r.IsReady(context.Background(), "", "web", "staging"); err == nil {
		t.Errorf("expected error for empty tenantID, got nil")
	}
	if _, err := r.IsReady(context.Background(), "tn-x", "web", ""); err == nil {
		t.Errorf("expected error for empty envName, got nil")
	}
}

// unused-symbol guard — avoid "imported and not used" if a future
// refactor strips the import. Catches the regression at compile time.
var _ = metav1.ListOptions{}
