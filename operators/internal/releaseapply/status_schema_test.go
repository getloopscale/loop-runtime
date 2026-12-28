// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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

var (
	newerSchemaOnce sync.Once
	newerSchemaErr  error
)

// installNewerSchema gives the EnvironmentRelease CRD the schema of a newer operator: the
// same as this binary's, plus futureField at the root of the status, inside the intent and
// inside each component observation. The CRD chart has its own lifecycle and keeps its
// CRDs, so an operator rolled back still runs against the newer CRD. The change is made
// once per API server and kept: the other tests write none of these optional fields, and
// a restore would leave the tests after it racing the API server's schema cache.
func installNewerSchema(t *testing.T) {
	t.Helper()
	cluster(t)
	newerSchemaOnce.Do(func() { newerSchemaErr = addFutureFields(context.Background()) })
	if newerSchemaErr != nil {
		t.Fatal(newerSchemaErr)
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

// stored is the release as the API server holds it, unstructured, so it shows the fields
// this binary does not know.
func stored(t *testing.T, key types.NamespacedName) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(loopruntimev1.GroupVersion.WithKind("EnvironmentRelease"))
	if err := admin.Get(context.Background(), key, u); err != nil {
		t.Fatal(err)
	}
	return u
}

// requireUnchanged fails unless the release holds exactly the status of before, every
// field of the newer operator with its value, and was not written since.
func requireUnchanged(t *testing.T, key types.NamespacedName, before *unstructured.Unstructured, writeErr error) {
	t.Helper()
	after := stored(t, key)
	if after.GetResourceVersion() != before.GetResourceVersion() {
		t.Errorf("the release was written (resourceVersion %s, then %s; write error: %v); want no write",
			before.GetResourceVersion(), after.GetResourceVersion(), writeErr)
	}
	if !equality.Semantic.DeepEqual(after.Object["status"], before.Object["status"]) {
		t.Errorf("status %v after the older operator's write (write error: %v); want the newer operator's %v kept as it was",
			after.Object["status"], writeErr, before.Object["status"])
	}
	for _, path := range [][]string{{"status", futureField}, {"status", "intent", futureField}} {
		if _, found, _ := unstructured.NestedString(after.Object, path...); !found {
			t.Errorf("%s is gone (write error: %v); want every field of the newer operator kept", strings.Join(path, "."), writeErr)
		}
	}
}

func TestOlderOperatorKeepsTheStatusANewerOneWrote(t *testing.T) {
	key := releaseWithIntent(t)
	// The intent and the conditions are fields of schema 1, whatever schema this build knows.
	if v := read(t, key).Status.SchemaVersion; v != 1 {
		t.Fatalf("status.schemaVersion %d after the operator recorded the intent; want 1, the schema of its fields", v)
	}
	installNewerSchema(t)
	applyAsNewerOperator(t, key)

	// This binary, rolled back to, records what its effects observed: the component is now
	// Ready. It reads the release into its own types, which have no futureField.
	held := read(t, key)
	status := *held.Status.DeepCopy()
	status.Components[0].State = loopruntimev1.ComponentReady
	before := stored(t, key)
	writeErr := releaseapply.RecordStatus(context.Background(), admin, held, status)
	if !errors.Is(writeErr, releaseapply.ErrNewerStatusSchema) {
		t.Errorf("RecordStatus on a status of schema %d: %v; want ErrNewerStatusSchema before any write", newerSchemaVersion, writeErr)
	}
	requireUnchanged(t, key, before, writeErr)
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
	rec, err := releaseapply.New(releaseapply.Reconciler{Client: admin, Reader: admin, Effects: directStatus{applyOnly: effects, c: admin}, Events: reported})
	if err != nil {
		t.Fatal(err)
	}
	before, held := refusals(t), stored(t, key)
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
	requireUnchanged(t, key, held, stepErr)
}

func TestOperatorWithoutTheSchemaFenceIsRefusedByTheAPIServer(t *testing.T) {
	key := releaseWithIntent(t)
	installNewerSchema(t)
	applyAsNewerOperator(t, key)
	ctx := context.Background()
	const refusal = "status.schemaVersion stays once set"

	// An operator built before the schema fence sends the status it knows and no
	// schemaVersion, under the same field manager.
	before := stored(t, key)
	err := admin.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(statusApply(key, knownStatus(read(t, key), 0))),
		client.FieldOwner(releaseapply.FieldManagerStatus))
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("status apply without schemaVersion over schema %d: %v; want the CRD to refuse it", newerSchemaVersion, err)
	}
	requireUnchanged(t, key, before, err)

	// A status update that leaves the status out removes all of it.
	whole := stored(t, key)
	delete(whole.Object, "status")
	err = admin.Status().Update(ctx, whole)
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("status update without a status over schema %d: %v; want the CRD to refuse it", newerSchemaVersion, err)
	}
	requireUnchanged(t, key, before, err)

	// So does a merge patch of the status to null.
	err = admin.Status().Patch(ctx, stored(t, key), client.RawPatch(types.MergePatchType, []byte(`{"status":null}`)))
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("status merge patch to null over schema %d: %v; want the CRD to refuse it", newerSchemaVersion, err)
	}
	requireUnchanged(t, key, before, err)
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
	// The reconciler goes on to the revision's effects too.
	effects := &recorder{}
	if err := step(t, reconciler(t, admin, admin, effects), key); err != nil || effects.count() != 1 {
		t.Errorf("reconcile of a status of this operator's schema: %v, %d effects; want the effects started once", err, effects.count())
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

// writeCounter is a client that counts the status writes it is asked for, and makes none.
type writeCounter struct {
	client.Client
	writes int
}

func (c *writeCounter) Status() client.SubResourceWriter { return statusWriteCounter{c} }

type statusWriteCounter struct {
	*writeCounter
}

func (w statusWriteCounter) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	w.writes++
	return errors.New("status create attempted")
}

func (w statusWriteCounter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	w.writes++
	return errors.New("status update attempted")
}

func (w statusWriteCounter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	w.writes++
	return errors.New("status patch attempted")
}

func (w statusWriteCounter) Apply(context.Context, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
	w.writes++
	return errors.New("status apply attempted")
}

func TestRecordStatusRefusesANewerSchemaBeforeAnyRequest(t *testing.T) {
	for _, v := range []int64{loopruntimev1.EnvironmentReleaseStatusSchemaVersion + 1, loopruntimev1.EnvironmentReleaseStatusSchemaVersion + 2} {
		release := &loopruntimev1.EnvironmentRelease{}
		release.Name, release.Namespace, release.Status.SchemaVersion = "environment", "app", v
		c := &writeCounter{}
		err := releaseapply.RecordStatus(context.Background(), c, release, release.Status)
		if !errors.Is(err, releaseapply.ErrNewerStatusSchema) || c.writes != 0 {
			t.Errorf("RecordStatus on a status of schema %d: %v after %d status writes; want ErrNewerStatusSchema before any", v, err, c.writes)
		}
	}
}

func TestReleaseWithAStatusWrittenBeforeTheSchemaVersionKeepsWorking(t *testing.T) {
	// A release whose status an operator built before schemaVersion wrote: the status has
	// an intent and no schemaVersion. The operator's first stamped write and an update of
	// the spec are both accepted.
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	ctx := context.Background()
	held := read(t, key)
	intent, err := releaseapply.IntentOf(held)
	if err != nil {
		t.Fatal(err)
	}
	legacy := map[string]any{
		"observedGeneration": held.Generation, "observedRevision": intent.Revision, "phase": string(loopruntimev1.ReleaseAccepted),
		"intent": map[string]any{"epoch": intent.Epoch, "revision": intent.Revision, "generation": intent.Generation, "snapshotDigest": intent.SnapshotDigest},
	}
	if err := admin.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(statusApply(key, legacy)),
		client.FieldOwner(releaseapply.FieldManagerStatus)); err != nil {
		t.Fatalf("status without schemaVersion on a release with no status: %v", err)
	}
	if _, found, _ := unstructured.NestedInt64(stored(t, key).Object, "status", "schemaVersion"); found {
		t.Fatal("the legacy status carries schemaVersion; want none")
	}

	// The spec moves to revision 2 over the legacy status.
	next := read(t, key)
	next.Spec.Revision, next.Spec.Snapshot = 2, []byte("snapshot-2")
	if err := admin.Update(ctx, next); err != nil {
		t.Fatalf("spec update over a status without schemaVersion: %v", err)
	}

	// The operator records revision 2's intent: its first stamped write.
	rec := reconciler(t, admin, admin, &recorder{})
	for range 2 { // the finalizer, then the intent
		if err := step(t, rec, key); err != nil {
			t.Fatalf("reconcile over a status without schemaVersion: %v", err)
		}
	}
	after := read(t, key)
	if after.Status.Intent == nil || after.Status.Intent.Revision != 2 || after.Status.SchemaVersion != 1 {
		t.Fatalf("intent %+v, schemaVersion %d; want the intent of revision 2 stamped with schema 1", after.Status.Intent, after.Status.SchemaVersion)
	}

	// And the spec still moves once the status is stamped.
	next = read(t, key)
	next.Spec.Revision, next.Spec.Snapshot = 3, []byte("snapshot-3")
	if err := admin.Update(ctx, next); err != nil {
		t.Fatalf("spec update over a stamped status: %v", err)
	}
}

func TestRecordStatusRefusesAFieldNoPublishedReleaseKnows(t *testing.T) {
	// A table where the diagnosis's pod and container are fields of schema 2: the fields
	// of the release that introduces them. The operator writes such a field only once
	// schema 2 is writable, or when the status it read already holds it, written by a
	// newer operator before a rollback.
	since := maps.Clone(releaseapply.FieldSince)
	since["components[].diagnosis.pod"] = 2
	since["components[].diagnosis.container"] = 2
	since["conditions[].observedGeneration"] = 2
	diagnosed := func(d loopruntimev1.PodDiagnosis) loopruntimev1.EnvironmentReleaseStatus {
		return loopruntimev1.EnvironmentReleaseStatus{Components: []loopruntimev1.ComponentStatus{{Name: "web", Diagnosis: &d}}}
	}
	withPod := diagnosed(loopruntimev1.PodDiagnosis{Pod: "web-0"})
	withPodAndContainer := diagnosed(loopruntimev1.PodDiagnosis{Pod: "web-0", Container: "app"})
	withoutField := loopruntimev1.EnvironmentReleaseStatus{Components: []loopruntimev1.ComponentStatus{{Name: "web"}}}
	// The same field on another element of a list is another field: web's pod does not let
	// the operator write worker's.
	webPod := loopruntimev1.EnvironmentReleaseStatus{Components: []loopruntimev1.ComponentStatus{
		{Name: "web", Diagnosis: &loopruntimev1.PodDiagnosis{Pod: "web-0"}}, {Name: "worker"}}}
	webAndWorkerPod := loopruntimev1.EnvironmentReleaseStatus{Components: []loopruntimev1.ComponentStatus{
		{Name: "web", Diagnosis: &loopruntimev1.PodDiagnosis{Pod: "web-0"}}, {Name: "worker", Diagnosis: &loopruntimev1.PodDiagnosis{Pod: "worker-0"}}}}
	condition := func(conditionType string) loopruntimev1.EnvironmentReleaseStatus {
		return loopruntimev1.EnvironmentReleaseStatus{Conditions: []metav1.Condition{{
			Type: conditionType, Status: metav1.ConditionTrue, Reason: "Ready", ObservedGeneration: 1,
			LastTransitionTime: metav1.NewTime(time.Unix(0, 0))}}}
	}
	for _, tc := range []struct {
		name     string
		read     loopruntimev1.EnvironmentReleaseStatus
		status   loopruntimev1.EnvironmentReleaseStatus
		writable int64
		refused  string
	}{
		{"a field of schema 2 with schema 1 writable", withoutField, withPod, 1, "components[name=web].diagnosis.pod"},
		{"a field of schema 2 with schema 2 writable", withoutField, withPod, 2, ""},
		{"fields of schema 1 with schema 1 writable", withoutField, withoutField, 1, ""},
		{"a field of schema 2 the status read holds, with schema 1 writable", withPod, withPod, 1, ""},
		{"a field of schema 2 next to one the status read holds", withPod, withPodAndContainer, 1, "components[name=web].diagnosis.container"},
		{"a field of schema 2 the status read holds on another component", webPod, webAndWorkerPod, 1, "components[name=worker].diagnosis.pod"},
		{"a field of schema 2 the status read holds on its own condition", condition("Ready"), condition("Ready"), 1, ""},
		{"a field of schema 2 the status read holds only on another writer's condition", condition("External"), condition("Ready"), 1, "conditions[type=Ready].observedGeneration"},
	} {
		release := &loopruntimev1.EnvironmentRelease{Status: *tc.read.DeepCopy()}
		release.Name, release.Namespace = "environment", "app"
		c := &writeCounter{}
		err := releaseapply.RecordStatusWith(context.Background(), c, release, tc.status, since, tc.writable)
		if tc.refused != "" && (!errors.Is(err, releaseapply.ErrUnreleasedStatusSchema) || !strings.Contains(err.Error(), tc.refused) || c.writes != 0) {
			t.Errorf("%s: %v after %d status writes; want ErrUnreleasedStatusSchema for %s before any", tc.name, err, c.writes, tc.refused)
		}
		// The counting client answers every apply with an error of its own.
		if tc.refused == "" && (c.writes != 1 || err == nil || !strings.Contains(err.Error(), "status apply attempted")) {
			t.Errorf("%s: %v after %d status writes; want the status applied", tc.name, err, c.writes)
		}
	}
}
