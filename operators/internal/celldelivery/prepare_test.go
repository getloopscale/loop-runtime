// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery

import (
	"errors"
	"testing"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

var target = Target{
	Namespace: "loop-runtime-tenant-a-shop-production",
	Identity: loopruntimev1.EnvironmentIdentity{
		TenantUID: "0a000000-0000-4000-8000-000000000001", ProjectUID: "0b000000-0000-4000-8000-000000000001",
		EnvironmentUID: "0c000000-0000-4000-8000-000000000001",
	},
}

const rendered = `apiVersion: v1
kind: Service
metadata:
  name: shop-api
  namespace: loop-runtime-tenant-a-shop-production
  labels:
    runtime.getloopscale.com/tenant: tenant-a
spec:
  ports:
  - port: 8080
`

// The renderer names an environment by its tenant, project and environment
// names; the cell checks the platform's UUIDs. Preparation adds them and keeps
// every label the renderer wrote.
func TestPrepareLabelsTheObjectWithTheEnvironmentUIDs(t *testing.T) {
	obj, err := Prepare([]byte(rendered), target)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"runtime.getloopscale.com/tenant": "tenant-a",
		TenantUIDLabel:                    target.Identity.TenantUID,
		ProjectUIDLabel:                   target.Identity.ProjectUID,
		EnvironmentUIDLabel:               target.Identity.EnvironmentUID,
	}
	got := obj.GetLabels()
	if len(got) != len(want) {
		t.Errorf("labels %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("label %s = %q, want %q", k, got[k], v)
		}
	}
	if obj.GetKind() != "Service" || obj.GetName() != "shop-api" || obj.GetNamespace() != target.Namespace {
		t.Errorf("object %s %s/%s changed identity", obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
}

func TestPrepareRefusesWhatItCannotPlace(t *testing.T) {
	cases := map[string]struct {
		doc  string
		want error
	}{
		"another namespace": {
			doc:  `{"apiVersion":"v1","kind":"Service","metadata":{"name":"s","namespace":"loop-runtime-tenant-b-shop-production"}}`,
			want: ErrForeignNamespace,
		},
		"no namespace": {
			doc:  `{"apiVersion":"v1","kind":"Service","metadata":{"name":"s"}}`,
			want: ErrForeignNamespace,
		},
		"another environment's UID": {
			doc: `{"apiVersion":"v1","kind":"Service","metadata":{"name":"s","namespace":"loop-runtime-tenant-a-shop-production",` +
				`"labels":{"runtime.getloopscale.com/environment-uid":"0c000000-0000-4000-8000-000000000002"}}}`,
			want: ErrIdentityConflict,
		},
		"two documents": {
			doc:  rendered + "---\n" + rendered,
			want: ErrNotOneObject,
		},
		"no kind": {
			doc:  `{"apiVersion":"v1","metadata":{"name":"s","namespace":"loop-runtime-tenant-a-shop-production"}}`,
			want: ErrNotOneObject,
		},
	}
	for name, tc := range cases {
		if obj, err := Prepare([]byte(tc.doc), target); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v (object %v), want %v", name, err, obj, tc.want)
		}
	}
}
