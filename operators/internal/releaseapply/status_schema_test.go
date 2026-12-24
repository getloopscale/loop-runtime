// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// futureField is a status field that a newer operator writes and this binary does not know.
const futureField = "futureField"

// newerSchemaVersion is the status schema of the newer operator the tests simulate.
const newerSchemaVersion = loopruntimev1.EnvironmentReleaseStatusSchemaVersion + 1

var newerSchemaOnce sync.Once

// installNewerSchema gives the EnvironmentRelease CRD the schema of a newer operator: the
// same as this binary's, plus futureField at the root of the status, inside the intent and
// inside each component observation. The CRD chart has its own lifecycle and keeps its
// CRDs, so an operator rolled back still runs against the newer CRD. The change is made
// once per API server and kept: the other tests write none of these optional fields, and
// a restore would leave the tests after it racing the API server's schema cache.
func installNewerSchema(t *testing.T) {
	t.Helper()
	cluster(t)
	var installErr error
	newerSchemaOnce.Do(func() { installErr = addFutureFields(context.Background()) })
	if installErr != nil {
		t.Fatal(installErr)
	}
}

func addFutureFields(ctx context.Context) error {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	if err := admin.Get(ctx, types.NamespacedName{Name: "environmentreleases.runtime.getloopscale.com"}, crd); err != nil {
		return err
	}
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || len(versions) != 1 {
		return fmt.Errorf("CRD versions %v: %v", versions, err)
	}
	version := versions[0].(map[string]any)
	status := []string{"schema", "openAPIV3Schema", "properties", "status", "properties"}
	for _, path := range [][]string{
		status,
		append(slices.Clone(status), "intent", "properties"),
		append(slices.Clone(status), "components", "items", "properties"),
	} {
		if err := unstructured.SetNestedField(version, map[string]any{"type": "string"}, append(path, futureField)...); err != nil {
			return fmt.Errorf("add %s under %v: %w", futureField, path, err)
		}
	}
	versions[0] = version
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		return err
	}
	return admin.Update(ctx, crd)
}

// statusApply is a status apply of the release with the given status.
func statusApply(key types.NamespacedName, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
		"metadata": map[string]any{"name": key.Name, "namespace": key.Namespace},
		"status":   status,
	}}
}

// knownStatus is the status the release holds, in the fields this binary knows, with one
// component observation for the intent and the given schema version (0 leaves it out).
func knownStatus(held *loopruntimev1.EnvironmentRelease, schemaVersion int64) map[string]any {
	status := map[string]any{
		"observedGeneration": held.Status.ObservedGeneration,
		"observedRevision":   held.Status.ObservedRevision,
		"phase":              string(held.Status.Phase),
		"intent": map[string]any{
			"epoch": held.Status.Intent.Epoch, "revision": held.Status.Intent.Revision,
			"generation": held.Status.Intent.Generation, "snapshotDigest": held.Status.Intent.SnapshotDigest,
		},
		"components": []any{map[string]any{
			"name": "web", "role": "server", "epoch": held.Status.Intent.Epoch, "revision": held.Status.Intent.Revision,
			"generation": held.Status.Intent.Generation, "state": "Progressing", "reason": "Rollout",
		}},
	}
	if schemaVersion != 0 {
		status["schemaVersion"] = schemaVersion
	}
	return status
}

// applyAsNewerOperator writes the status a newer operator writes, under the operator's
// status field manager: what the release holds, one component observation, futureField
// at the root, in the intent and in the observation, and the newer schema version. It
// retries only while the API server still serves the schema before installNewerSchema,
// and fails when the newer schema does not take effect.
func applyAsNewerOperator(t *testing.T, key types.NamespacedName) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		status := knownStatus(read(t, key), newerSchemaVersion)
		status[futureField] = "status"
		status["intent"].(map[string]any)[futureField] = "intent"
		status["components"].([]any)[0].(map[string]any)[futureField] = "component"
		err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(statusApply(key, status)),
			client.FieldOwner(releaseapply.FieldManagerStatus))
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "field not declared in schema") || time.Now().After(deadline) {
			t.Fatalf("apply as the newer operator: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// releaseWithIntent creates a release and takes it through the finalizer and the intent.
func releaseWithIntent(t *testing.T) types.NamespacedName {
	t.Helper()
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	rec := reconciler(t, admin, admin, &recorder{})
	for range 2 {
		if err := step(t, rec, key); err != nil {
			t.Fatal(err)
		}
	}
	return key
}

// requireNewerFieldsKept fails unless the release still holds every field the newer
// operator wrote.
func requireNewerFieldsKept(t *testing.T, key types.NamespacedName, intentDigest string, writeErr error) {
	t.Helper()
	after := &unstructured.Unstructured{}
	after.SetGroupVersionKind(loopruntimev1.GroupVersion.WithKind("EnvironmentRelease"))
	if err := admin.Get(context.Background(), key, after); err != nil {
		t.Fatal(err)
	}
	for _, path := range [][]string{{"status", futureField}, {"status", "intent", futureField}} {
		if _, found, _ := unstructured.NestedString(after.Object, path...); !found {
			t.Errorf("%s is gone after the older operator wrote the status (write error: %v); want every field of the newer operator kept",
				strings.Join(path, "."), writeErr)
		}
	}
	components, _, _ := unstructured.NestedSlice(after.Object, "status", "components")
	if len(components) != 1 || components[0].(map[string]any)[futureField] == nil {
		t.Errorf("components %v after the older operator wrote the status (write error: %v); want the observation and its %s kept",
			components, writeErr, futureField)
	}
	if v, _, _ := unstructured.NestedInt64(after.Object, "status", "schemaVersion"); v != newerSchemaVersion {
		t.Errorf("status.schemaVersion %d; want the newer operator's %d kept", v, newerSchemaVersion)
	}
	if intent, found, _ := unstructured.NestedMap(after.Object, "status", "intent"); !found || intent["snapshotDigest"] != intentDigest {
		t.Errorf("intent %v; want the intent kept", intent)
	}
}

func TestOlderOperatorKeepsTheStatusANewerOneWrote(t *testing.T) {
	key := releaseWithIntent(t)
	if v := read(t, key).Status.SchemaVersion; v != loopruntimev1.EnvironmentReleaseStatusSchemaVersion {
		t.Fatalf("status.schemaVersion %d after the operator recorded the intent; want this operator's schema %d", v, loopruntimev1.EnvironmentReleaseStatusSchemaVersion)
	}
	installNewerSchema(t)
	applyAsNewerOperator(t, key)

	// This binary, rolled back to, records what its effects observed: the component is now
	// Ready. It reads the release into its own types, which have no futureField.
	held := read(t, key)
	status := *held.Status.DeepCopy()
	status.Components[0].State = loopruntimev1.ComponentReady
	writeErr := releaseapply.RecordStatus(context.Background(), admin, held, status)
	if !errors.Is(writeErr, releaseapply.ErrNewerStatusSchema) {
		t.Errorf("RecordStatus on a status of schema %d: %v; want ErrNewerStatusSchema before any write", newerSchemaVersion, writeErr)
	}
	requireNewerFieldsKept(t, key, held.Status.Intent.SnapshotDigest, writeErr)
}

// refusals reads the counter of reconciles refused for a newer status schema.
func refusals(t *testing.T) float64 {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "loop_runtime_cell_operator_newer_status_schema_refusals_total" {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatal("loop_runtime_cell_operator_newer_status_schema_refusals_total is not registered")
	return 0
}

func TestOlderOperatorRefusesVisiblyAndStartsNoEffect(t *testing.T) {
	key := releaseWithIntent(t)
	installNewerSchema(t)
	applyAsNewerOperator(t, key)

	effects := &recorder{}
	reported := events.NewFakeRecorder(10)
	rec, err := releaseapply.New(releaseapply.Reconciler{Client: admin, Reader: admin, Effects: effects, Events: reported})
	if err != nil {
		t.Fatal(err)
	}
	before := refusals(t)
	stepErr := step(t, rec, key)
	if !errors.Is(stepErr, releaseapply.ErrNewerStatusSchema) {
		t.Errorf("reconcile of a status of schema %d: %v; want ErrNewerStatusSchema", newerSchemaVersion, stepErr)
	}
	if n := effects.count(); n != 0 {
		t.Errorf("%d effects started on a release a newer operator wrote; want none", n)
	}
	select {
	case e := <-reported.Events:
		if !strings.HasPrefix(e, corev1.EventTypeWarning+" "+releaseapply.ReasonNewerStatusSchema+" ") {
			t.Errorf("event %q; want a Warning %s", e, releaseapply.ReasonNewerStatusSchema)
		}
	default:
		t.Errorf("no event on the refused release; want a Warning %s", releaseapply.ReasonNewerStatusSchema)
	}
	if got := refusals(t) - before; got != 1 {
		t.Errorf("the refusal counter grew by %v; want 1", got)
	}
	requireNewerFieldsKept(t, key, read(t, key).Status.Intent.SnapshotDigest, stepErr)
}

func TestOperatorWithoutTheSchemaFenceIsRefusedByTheAPIServer(t *testing.T) {
	key := releaseWithIntent(t)
	installNewerSchema(t)
	applyAsNewerOperator(t, key)

	// An operator built before the schema fence sends the status it knows and no
	// schemaVersion, under the same field manager.
	held := read(t, key)
	err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(statusApply(key, knownStatus(held, 0))),
		client.FieldOwner(releaseapply.FieldManagerStatus))
	if err == nil || !strings.Contains(err.Error(), "status.schemaVersion never goes back or away") {
		t.Errorf("status apply without schemaVersion over schema %d: %v; want the CRD to refuse it", newerSchemaVersion, err)
	}
	requireNewerFieldsKept(t, key, held.Status.Intent.SnapshotDigest, err)
}

func TestOperatorKeepsOperatingOnTheStatusOfItsOwnSchema(t *testing.T) {
	// A newer operator of the same status schema, the release K+1 of a two-step field
	// rollout, wrote the status: this operator goes on writing it, and keeps what it holds.
	key := releaseWithIntent(t)
	err := admin.Status().Apply(context.Background(),
		client.ApplyConfigurationFromUnstructured(statusApply(key, knownStatus(read(t, key), loopruntimev1.EnvironmentReleaseStatusSchemaVersion))),
		client.FieldOwner(releaseapply.FieldManagerStatus))
	if err != nil {
		t.Fatal(err)
	}
	held := read(t, key)
	status := *held.Status.DeepCopy()
	status.Components[0].State = loopruntimev1.ComponentReady
	if err := releaseapply.RecordStatus(context.Background(), admin, held, status); err != nil {
		t.Fatalf("RecordStatus on a status of this operator's schema: %v", err)
	}
	after := read(t, key)
	if len(after.Status.Components) != 1 || after.Status.Components[0].State != loopruntimev1.ComponentReady || after.Status.Intent == nil ||
		*after.Status.Intent != *held.Status.Intent {
		t.Errorf("components %+v, intent %+v; want the observation Ready and the intent kept", after.Status.Components, after.Status.Intent)
	}
}

func TestUnknownStatusFieldIsRefusedNotPruned(t *testing.T) {
	// The release's schema is structural and prunes unknown fields. Every write of the
	// operator is a server-side apply, which refuses a field the schema does not declare
	// instead of pruning it, so a field this binary sends and the CRD does not know fails
	// loudly.
	key := releaseWithIntent(t)
	status := knownStatus(read(t, key), loopruntimev1.EnvironmentReleaseStatusSchemaVersion)
	status["undeclaredField"] = "x"
	err := admin.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(statusApply(key, status)),
		client.FieldOwner(releaseapply.FieldManagerStatus))
	if err == nil || !strings.Contains(err.Error(), "undeclaredField") {
		t.Errorf("status apply with an undeclared field: %v; want a refusal naming it", err)
	}
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	if err := admin.Get(context.Background(), types.NamespacedName{Name: "environmentreleases.runtime.getloopscale.com"}, crd); err != nil {
		t.Fatal(err)
	}
	if keep, _, _ := unstructured.NestedBool(crd.Object, "spec", "preserveUnknownFields"); keep {
		t.Error("the CRD preserves unknown fields; want a structural schema that refuses them on apply")
	}
}
