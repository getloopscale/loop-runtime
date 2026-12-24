// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secretsync

import (
	"context"
	"testing"
)

// A tenant secret reaches its app through the ExternalSecret of its target, which External
// Secrets resolves with the loop-runtime-broker webhook from the API's store. Setting and
// deleting a secret writes ExternalSecrets and nothing else: the core Secret that used to hold
// the value was a plaintext copy nothing read, and every Velero backup of the namespace carried
// it too (#1402). The manager no longer holds a client for the core cluster at all.
func TestSetAndDeleteSecretTouchOnlyExternalSecrets(t *testing.T) {
	dyn := newRuntimeFake()
	mgr := &SecretK8sManager{runtimeDynamic: dyn, tenantCells: fixedCell("cell-0"), runtimeCellID: "cell-0"}
	ref := shopSecret("api", "API_KEY")

	if err := mgr.CreateSecret(context.Background(), ref); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if err := mgr.CreateSecret(context.Background(), ref); err != nil {
		t.Fatalf("CreateSecret again: %v", err)
	}
	if err := mgr.DeleteSecret(context.Background(), ref); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}

	actions := dyn.Actions()
	if len(actions) == 0 {
		t.Fatal("setting and deleting a secret made no cluster call; the test exercises nothing")
	}
	for _, action := range actions {
		if action.GetResource() != externalSecretGVR {
			t.Errorf("got %s on %s; the manager writes ExternalSecrets only", action.GetVerb(), action.GetResource())
		}
	}
}
