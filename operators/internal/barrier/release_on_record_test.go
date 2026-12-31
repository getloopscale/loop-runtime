// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// recordsByEnvironment is the records the webhook reads, by environment.
type recordsByEnvironment map[string]Record

func (r recordsByEnvironment) Admit(context.Context, string, Attempt) error {
	return errors.New("no attempt is admitted here")
}

func (r recordsByEnvironment) Get(_ context.Context, environment string) (Record, error) {
	rec, ok := r[environment]
	if !ok {
		return Record{}, errors.New("no record")
	}
	return rec, nil
}

// namespacesByName is the namespaces the webhook reads, by name.
type namespacesByName struct {
	client.Reader
	byName map[string]*corev1.Namespace
}

func (n namespacesByName) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	ns, ok := n.byName[key.Name]
	if !ok {
		return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
	}
	ns.DeepCopyInto(obj.(*corev1.Namespace))
	return nil
}

// removal is the operator's update of an object that removes finalizers and names no attempt.
func removal(t *testing.T, resource metav1.GroupVersionResource, namespace, name string, before, after []string, deleted bool) *admissionv1.AdmissionRequest {
	t.Helper()
	obj := func(finalizers []string) runtime.RawExtension {
		meta := map[string]any{"namespace": namespace, "name": name, "finalizers": finalizers}
		if deleted {
			meta["deletionTimestamp"] = "2026-12-30T00:00:00Z"
		}
		raw, err := json.Marshal(map[string]any{"metadata": meta})
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	return &admissionv1.AdmissionRequest{Operation: admissionv1.Update, Resource: resource, Namespace: namespace, Name: name,
		OldObject: obj(before), Object: obj(after)}
}

var (
	roleBindings = metav1.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "rolebindings"}
	releases     = metav1.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: "v1", Resource: "environmentreleases"}
	roots        = metav1.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: "v1", Resource: "ownershiproots"}
)

// The operator's removal of a finalizer that names no attempt passes only where its decision is
// already on record in a state no later write takes back (#1528): the release of a hold whose
// namespace the drained record holds as released, of the hold of a namespace created again for
// cleanup, and of a release being deleted in a namespace the drained record holds as deleting.
// Every other removal is refused, so it goes through an attempt the record fences by generation.
func TestARemovalWithNoAttemptPassesOnlyOnADecisionOnRecord(t *testing.T) {
	const env, name = "shop", "shop-a"
	uid := types.UID("uid-a")
	envNS := func(u types.UID) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: u, Labels: map[string]string{EnvironmentLabel: env}}}
	}
	cleanupNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-again", Labels: map[string]string{CleanupLabel: env}}}
	plainNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}}
	drained := func(edit func(*Record)) Record {
		r := Record{Phase: PhaseClosing, Namespaces: []string{name}}
		if edit != nil {
			edit(&r)
		}
		return r
	}
	released := drained(func(r *Record) { r.Released = []string{name + "/" + string(uid)} })
	deleting := drained(func(r *Record) { r.Deleting = []string{name + "/" + string(uid)} })
	holdRemoval := func() *admissionv1.AdmissionRequest {
		return removal(t, roleBindings, name, HoldName, []string{HoldFinalizer}, nil, false)
	}
	releaseRemoval := func(deleted bool) *admissionv1.AdmissionRequest {
		return removal(t, releases, name, "shop-1", []string{loopruntimev1.EnvironmentReleaseFinalizer}, nil, deleted)
	}
	for _, tc := range []struct {
		name    string
		ns      *corev1.Namespace
		record  Record
		req     *admissionv1.AdmissionRequest
		refusal string
	}{
		{"the hold of a namespace released on record", envNS(uid), released, holdRemoval(), ""},
		{"a release being deleted in a namespace deleting on record", envNS(uid), deleting, releaseRemoval(true), ""},
		{"the hold of a namespace created again for cleanup and marked for it", cleanupNS, drained(func(r *Record) { r.Cleanup = []string{name} }), holdRemoval(), ""},
		{"the hold on an open record", envNS(uid), Record{Phase: PhaseOpen, Namespaces: []string{name}, Released: released.Released}, holdRemoval(), "closed and drained"},
		{"the hold on a record with a write pending", envNS(uid), drained(func(r *Record) {
			r.Released = released.Released
			r.Pending = map[string]Attempt{"a": {}}
		}), holdRemoval(), "closed and drained"},
		{"the hold of a namespace not released", envNS(uid), drained(nil), holdRemoval(), "no release of the hold"},
		{"the hold of a namespace created again under a released name", envNS("uid-b"), released, holdRemoval(), "no release of the hold"},
		{"the hold of a namespace only deleting on record", envNS(uid), deleting, holdRemoval(), "no release of the hold"},
		{"the hold's finalizer with another", envNS(uid), released, removal(t, roleBindings, name, HoldName, []string{HoldFinalizer, "example.io/a"}, nil, false), "more than one finalizer"},
		{"the hold's finalizer from another RoleBinding", envNS(uid), released, removal(t, roleBindings, name, "other", []string{HoldFinalizer}, nil, false), "only the release of a hold"},
		{"another finalizer of the hold", envNS(uid), released, removal(t, roleBindings, name, HoldName, []string{"example.io/a"}, nil, false), "only the release of a hold"},
		{"a root's finalizer", envNS(uid), released, removal(t, roots, name, "root", []string{"runtime.getloopscale.com/root"}, nil, false), "only the release of a hold"},
		{"every copy of a release's finalizer being deleted", envNS(uid), deleting, removal(t, releases, name, "shop-1", []string{loopruntimev1.EnvironmentReleaseFinalizer, loopruntimev1.EnvironmentReleaseFinalizer}, nil, true), ""},
		{"a release not being deleted", envNS(uid), deleting, releaseRemoval(false), "only the release of a hold"},
		{"a release in a namespace only released on record", envNS(uid), released, releaseRemoval(true), "no deletion"},
		{"a release in a namespace deleted again under the name", envNS("uid-b"), deleting, releaseRemoval(true), "no deletion"},
		{"a release on a Deleted record", envNS(uid), Record{Phase: PhaseDeleted, Namespaces: []string{name}, Deleting: deleting.Deleting}, releaseRemoval(true), "closed and drained"},
		{"a release in a namespace created again for cleanup", cleanupNS, drained(func(r *Record) { r.Cleanup = []string{name} }), releaseRemoval(true), "belongs to no environment"},
		{"the hold of a namespace with the cleanup label not marked for cleanup", cleanupNS, drained(nil), holdRemoval(), "not marked for cleanup"},
		{"the hold of a namespace of no environment", plainNS, released, holdRemoval(), "belongs to no environment"},
		{"the hold of a namespace that cannot be read", nil, released, holdRemoval(), "read namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byName := map[string]*corev1.Namespace{}
			if tc.ns != nil {
				byName[tc.ns.Name] = tc.ns
			}
			cfg := WebhookConfig{Record: recordsByEnvironment{env: tc.record}, Namespaces: namespacesByName{byName: byName}}
			got := cfg.releaseOnRecord(context.Background(), tc.req)
			switch {
			case tc.refusal == "" && got != "":
				t.Errorf("refused: %s", got)
			case tc.refusal != "" && !strings.Contains(got, tc.refusal):
				t.Errorf("answer %q, want a refusal containing %q", got, tc.refusal)
			}
		})
	}
}

// The webhook asks the record before it passes the writer's removal of a finalizer that names
// no attempt (#1528): an operator whose generation is behind cannot release a root's finalizer
// that way, while the release of a hold the record holds as released passes.
func TestTheWriterRemovesAFinalizerWithNoAttemptOnlyOnADecisionOnRecord(t *testing.T) {
	const env, name, writer = "shop", "shop-a", "system:serviceaccount:loop-runtime-system:cell-operator"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-a", Labels: map[string]string{EnvironmentLabel: env}}}
	record := Record{Phase: PhaseClosing, Namespaces: []string{name}, Released: []string{name + "/uid-a"}}
	cfg := WebhookConfig{Writer: writer, Record: recordsByEnvironment{env: record}, Namespaces: namespacesByName{byName: map[string]*corev1.Namespace{name: ns}}}
	request := func(resource metav1.GroupVersionResource, apiVersion, kind, objName, finalizer string) *admissionv1.AdmissionRequest {
		obj := func(finalizers []string) runtime.RawExtension {
			raw, err := json.Marshal(map[string]any{"apiVersion": apiVersion, "kind": kind,
				"metadata": map[string]any{"namespace": name, "name": objName, "finalizers": finalizers}})
			if err != nil {
				t.Fatal(err)
			}
			return runtime.RawExtension{Raw: raw}
		}
		return &admissionv1.AdmissionRequest{UID: "req", Operation: admissionv1.Update, Resource: resource, Namespace: name, Name: objName,
			UserInfo: authenticationv1.UserInfo{Username: writer}, OldObject: obj([]string{finalizer}), Object: obj(nil)}
	}
	root := cfg.answer(context.Background(), request(roots, loopruntimev1.GroupVersion.String(), "OwnershipRoot", "root", "runtime.getloopscale.com/root"))
	if root.Allowed || root.Result == nil || !strings.Contains(root.Result.Message, "only the release of a hold") {
		t.Errorf("the removal of a root's finalizer with no attempt: allowed %v, %+v, want refused", root.Allowed, root.Result)
	}
	hold := cfg.answer(context.Background(), request(roleBindings, "rbac.authorization.k8s.io/v1", "RoleBinding", HoldName, HoldFinalizer))
	if !hold.Allowed {
		t.Errorf("the release of a hold on record refused: %+v", hold.Result)
	}
	// A dry run stores nothing: it passes as every dry run does, before the record is asked.
	dry := request(roots, loopruntimev1.GroupVersion.String(), "OwnershipRoot", "root", "runtime.getloopscale.com/root")
	dry.DryRun = ptr(true)
	if got := cfg.answer(context.Background(), dry); !got.Allowed {
		t.Errorf("a dry run of the removal of a root's finalizer refused: %+v", got.Result)
	}
}
