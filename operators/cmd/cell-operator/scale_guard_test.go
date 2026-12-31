// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"context"
	"os"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// The release operator certifies a pause and a floor only through the scale guard as the
// chart registers it: the registration it checks is installed (scalebounds.Installed) is the
// one files/cell-barrier-registrations.yaml holds for the platform namespace the chart runs it
// in, so a cell that registers the guard elsewhere certifies nothing, and one that registers
// it as the chart does certifies.
func TestTheReleaseOperatorCertifiesThroughTheChartsScaleGuard(t *testing.T) {
	raw, err := os.ReadFile(registrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	certifier := scaleCertifier(nil, "loop-runtime-system")
	var chart *admissionregistrationv1.ValidatingWebhookConfiguration
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		if err := dec.Decode(vwc); err != nil {
			break
		}
		if vwc.Name == certifier.Registration {
			chart = vwc
		}
	}
	if chart == nil {
		t.Fatalf("the chart registers no %s", certifier.Registration)
	}
	scheme := k8sruntime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(chart.DeepCopy()).Build()
	if err := scalebounds.Installed(context.Background(), reader, certifier.Registration, certifier.Guard); err != nil {
		t.Fatalf("the chart's registration is not the one the release operator checks: %v", err)
	}
	elsewhere := scaleCertifier(nil, "elsewhere")
	if err := scalebounds.Installed(context.Background(), reader, elsewhere.Registration, elsewhere.Guard); err == nil {
		t.Fatal("a guard registered at another namespace's Service is taken for the chart's")
	}
}
