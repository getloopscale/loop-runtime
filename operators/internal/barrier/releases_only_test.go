// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func finalizerUpdate(t *testing.T, before, after []string) *admissionv1.AdmissionRequest {
	t.Helper()
	obj := func(finalizers []string) runtime.RawExtension {
		raw, err := json.Marshal(map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
			"metadata": map[string]any{"namespace": "env", "name": HoldName, "finalizers": finalizers},
		})
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	return &admissionv1.AdmissionRequest{Operation: admissionv1.Update, OldObject: obj(before), Object: obj(after)}
}

// releasesOnly admits an update that removes finalizers and nothing else: each finalizer kept
// was there before, as many times as it was.
func TestReleasesOnlyTakesOnlyARemovalOfFinalizers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after []string
		want          bool
	}{
		{"the hold's finalizer removed", []string{HoldFinalizer}, nil, true},
		{"one of three removed", []string{"example.io/a", HoldFinalizer, "example.io/c"}, []string{"example.io/a", "example.io/c"}, true},
		{"nothing removed", []string{HoldFinalizer}, []string{HoldFinalizer}, false},
		{"one removed, another added", []string{HoldFinalizer, "example.io/a"}, []string{"example.io/b"}, false},
		{"two removed, one kept twice", []string{"example.io/a", "example.io/b", "example.io/c"}, []string{"example.io/a", "example.io/a"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := releasesOnly(finalizerUpdate(t, tc.before, tc.after)); got != tc.want {
				t.Errorf("releasesOnly(%v -> %v) = %v, want %v", tc.before, tc.after, got, tc.want)
			}
		})
	}
}
