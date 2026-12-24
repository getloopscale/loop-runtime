// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// mappedProbes numbers the definitions of TestAnInstalledCRDIsMappedAtOnce, so that a run with
// -count installs new ones.
var mappedProbes atomic.Int64

// A definition installCRD returns is one the admin client can write at once: the API server
// marks a definition Established before its discovery serves the resource, and a client whose
// mapper does not find the kind refuses the write without sending it (#1344).
func TestAnInstalledCRDIsMappedAtOnce(t *testing.T) {
	ctx := context.Background()
	for range 40 {
		i := mappedProbes.Add(1)
		// The widgets' discovery changes just before, as when a test turns a version off and
		// on again.
		setServed(t, "v2", false)
		setServed(t, "v2", true)
		kind := fmt.Sprintf("MappedProbe%d", i)
		names := apiextensionsv1.CustomResourceDefinitionNames{Plural: fmt.Sprintf("mappedprobes%d", i), Singular: fmt.Sprintf("mappedprobe%d", i), Kind: kind, ListKind: kind + "List"}
		if err := installCRD(ctx, names, widgetVersion("v1", true)); err != nil {
			t.Fatal(err)
		}
		// The definitions go with the test: the processes sharing the API server read its
		// discovery.
		t.Cleanup(func() {
			crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: names.Plural + "." + widgetGroup()}}
			if err := admin.Delete(context.Background(), crd); err != nil {
				t.Errorf("delete %s: %v", crd.Name, err)
			}
		})
		if _, err := admin.RESTMapper().RESTMapping(schema.GroupKind{Group: widgetGroup(), Kind: kind}, "v1"); err != nil {
			t.Fatalf("definition %d of %s: installCRD returned, and the admin client cannot map it: %v", i, widgetGroup(), err)
		}
	}
}
