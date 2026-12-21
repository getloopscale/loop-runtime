// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// renderedDir holds what the API's renderer emits for each modality, checked
// against the renderer by TestCellDeliveryFixturesMatchTheRenderer in
// api/internal/manifests.
var renderedDir = filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-delivery")

// splitDocuments splits a multi-document YAML file into its documents.
func splitDocuments(t *testing.T, data []byte) [][]byte {
	t.Helper()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var docs [][]byte
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(doc)) > 0 {
			docs = append(docs, doc)
		}
	}
}

// The whole path a release takes on a cell, for every modality of the type
// matrix: the API's renderer output, prepared by the cell operator, written by
// the operator's identity under the registration the tenant controller wrote.
// Every object is admitted; the same object without preparation is refused for
// the missing environment UIDs.
func TestRenderedReleasesAreAdmittedAfterPreparation(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	fixtures, err := filepath.Glob(filepath.Join(renderedDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) == 0 {
		t.Fatalf("no rendered fixture in %s", renderedDir)
	}
	sort.Strings(fixtures)
	for _, fixture := range fixtures {
		modality := strings.TrimSuffix(filepath.Base(fixture), ".yaml")
		t.Run(modality, func(t *testing.T) {
			reg := &loopruntimev1.EnvironmentRegistration{}
			raw, err := os.ReadFile(filepath.Join("testdata", "registrations", modality+".yaml"))
			if err != nil {
				t.Fatalf("the %s modality has no registration fixture: %v", modality, err)
			}
			if err := yaml.UnmarshalStrict(raw, reg); err != nil {
				t.Fatalf("decode the %s registration: %v", modality, err)
			}
			if len(reg.Spec.Namespaces) != 1 || reg.Spec.Namespaces[0].Role != loopruntimev1.NamespaceRoleApp {
				t.Fatalf("the %s registration authorizes %v, want one App namespace", modality, reg.Spec.Namespaces)
			}
			nsName := reg.Spec.Namespaces[0].Name
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName, Labels: map[string]string{deliveryLabel: "true"}}}
			mustCreate(t, c.admin, ns)
			reg.Spec.Namespaces[0].UID = string(ns.UID)
			expectAllowed(t, "tenant controller writes the "+modality+" registration", c.registry.Create(ctx, reg))
			p, err := reg.ParameterFor(nsName)
			if err != nil {
				t.Fatal(err)
			}
			expectAllowed(t, "tenant controller writes the parameter", c.registry.Create(ctx, p))
			c.awaitParameter(t, nsName, reg.Spec.Identity, reg.Spec.Epoch)

			data, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatal(err)
			}
			docs := splitDocuments(t, data)
			if len(docs) == 0 {
				t.Fatalf("%s holds no object", fixture)
			}
			target := celldelivery.Target{Namespace: nsName, Identity: reg.Spec.Identity}
			for _, doc := range docs {
				bare, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: nsName, Identity: reg.Spec.Identity})
				if err != nil {
					t.Fatal(err)
				}
				what := bare.GetKind() + " " + bare.GetName()
				labels := bare.GetLabels()
				for _, k := range []string{celldelivery.TenantUIDLabel, celldelivery.ProjectUIDLabel, celldelivery.EnvironmentUIDLabel} {
					delete(labels, k)
				}
				bare.SetLabels(labels)
				expectPolicy(t, "operator writes the unprepared "+what, c.operator.Create(ctx, bare, client.DryRunAll), writesPolicy, "not labelled with the tenant, project and environment UIDs")

				prepared, err := celldelivery.Prepare(doc, target)
				if err != nil {
					t.Fatalf("prepare %s: %v", what, err)
				}
				expectAllowed(t, "operator writes the prepared "+what, c.operator.Create(ctx, prepared))
			}
		})
	}
}
