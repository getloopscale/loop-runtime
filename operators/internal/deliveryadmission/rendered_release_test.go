// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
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

// missingFields lists the paths of want that got lost or changed in got.
// Defaults the API server adds to got are not a loss.
func missingFields(want, got any, path string) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{path}
		}
		var lost []string
		for k, v := range w {
			lost = append(lost, missingFields(v, g[k], path+"."+k)...)
		}
		return lost
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return []string{path}
		}
		var lost []string
		for i := range w {
			lost = append(lost, missingFields(w[i], g[i], fmt.Sprintf("%s[%d]", path, i))...)
		}
		return lost
	case nil:
		return nil
	}
	if wn, ok := number(want); ok {
		if gn, ok := number(got); ok && wn == gn {
			return nil
		}
	}
	if fmt.Sprint(want) != fmt.Sprint(got) {
		return []string{fmt.Sprintf("%s=%v (stored %v)", path, want, got)}
	}
	return nil
}

// number reads a decoded JSON or YAML number, which one decoder gives as
// float64 and another as int64.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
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
				admittedRoutes(t, what, prepared)
				// Strict field validation turns a field the CRD does not know into a
				// refusal instead of a warning and a silent prune.
				want := prepared.DeepCopy()
				expectAllowed(t, "operator writes the prepared "+what, c.operator.Create(ctx, prepared, client.FieldValidation("Strict")))
				stored := &unstructured.Unstructured{}
				stored.SetGroupVersionKind(want.GroupVersionKind())
				if err := c.admin.Get(ctx, client.ObjectKeyFromObject(want), stored); err != nil {
					t.Fatalf("read back %s: %v", what, err)
				}
				if lost := missingFields(want.Object["spec"], stored.Object["spec"], "spec"); len(lost) > 0 {
					t.Errorf("%s lost what the operator wrote: %v", what, lost)
				}
				if want.GetKind() == "InterceptorRoute" {
					// The interceptor routes a host to the first route that claims it,
					// across namespaces: a route for a host outside the registration
					// is refused.
					foreign := want.DeepCopy()
					foreign.SetName(want.GetName() + "-foreign")
					foreign.SetResourceVersion("")
					if err := unstructured.SetNestedSlice(foreign.Object, []any{map[string]any{"hosts": []any{"shop.other-tenant.example.com"}}}, "spec", "rules"); err != nil {
						t.Fatal(err)
					}
					expectPolicy(t, "operator writes an InterceptorRoute for a foreign host", c.operator.Create(ctx, foreign), writesPolicy,
						"claims only hosts of the environment's registration")
				}
			}
		})
	}
}

// admittedRoutes checks a prepared object against the barrier's admission check of the routes:
// every rendered route leads only where an environment's routes may lead.
func admittedRoutes(t *testing.T, what string, prepared *unstructured.Unstructured) {
	t.Helper()
	gvk := prepared.GroupVersionKind()
	if gvk.Group != routes.Group {
		return
	}
	raw, err := json.Marshal(prepared.Object)
	if err != nil {
		t.Fatal(err)
	}
	resource := metav1.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}
	refs, err := routes.References(resource, raw)
	if err != nil {
		t.Fatalf("read the routes of %s: %v", what, err)
	}
	a := barrier.Attempt{Writer: "loop-runtime-operator", Verb: barrier.VerbCreate, Group: gvk.Group, Version: gvk.Version,
		Resource: resource.Resource, Namespace: prepared.GetNamespace(), Name: prepared.GetName(), Routes: refs}
	if err := roots.Admissible(barrier.Record{}, a); err != nil {
		t.Errorf("the barrier refuses the rendered %s: %v", what, err)
	}
}
