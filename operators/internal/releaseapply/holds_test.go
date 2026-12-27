// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// isEnvironmentWrite reports whether req writes in one of the environment's namespaces,
// other than a hold: an object, a root, or the release and its status.
func (f *effectsFixture) isEnvironmentWrite(req *http.Request) bool {
	if req.Method == http.MethodGet || strings.Contains(req.URL.Path, "/rolebindings") {
		return false
	}
	return slices.ContainsFunc(f.namespaces, func(ns string) bool { return strings.Contains(req.URL.Path, "/namespaces/"+ns+"/") })
}

// unheld returns the namespaces of the environment that have no hold of the operator.
func (f *effectsFixture) unheld(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, ns := range f.namespaces {
		rb := &rbacv1.RoleBinding{}
		err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, rb)
		switch {
		case apierrors.IsNotFound(err):
			out = append(out, ns)
		case err != nil:
			t.Fatal(err)
		case !slices.Equal(rb.Finalizers, []string{barrier.HoldFinalizer}) || !slices.Equal(rb.Subjects, []rbacv1.Subject{effectsSubject}) ||
			rb.RoleRef.Name != barrier.InventoryRole:
			out = append(out, ns)
		}
	}
	return out
}

// Every namespace the registration authorizes, the Run one included, is on the record and
// held before the first write in any of them: on a new record, on a record a pass before
// this one opened without a hold (the backfill), and before the status of a stalled
// revision.
func TestEveryNamespaceIsHeldBeforeTheFirstWriteInTheEnvironment(t *testing.T) {
	cases := map[string]struct {
		snapshot   func(string) []byte
		openBefore bool
		check      func(t *testing.T, f *effectsFixture)
	}{
		"a new record":                  {check: func(t *testing.T, f *effectsFixture) { f.liveRoot(t, "web-r1") }},
		"an open record without a hold": {openBefore: true, check: func(t *testing.T, f *effectsFixture) { f.liveRoot(t, "web-r1") }},
		"the status of a stalled revision": {
			snapshot: func(string) []byte { return []byte(`{"schemaVersion":999}`) },
			check:    func(t *testing.T, f *effectsFixture) { stalledWith(t, f, releaseapply.ReasonSnapshotInvalid) },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var f *effectsFixture
			var mu sync.Mutex
			var writes int
			var unheldAtWrite []string
			f = effectsFor(t, faults{runNamespace: true, snapshot: tc.snapshot, refuse: func(req *http.Request) error {
				if f != nil && f.isEnvironmentWrite(req) {
					mu.Lock()
					defer mu.Unlock()
					writes++
					if u := f.unheld(t); len(u) > 0 && unheldAtWrite == nil {
						unheldAtWrite = append(u, req.Method+" "+req.URL.Path)
					}
				}
				return nil
			}})
			env := releaseapply.Environment(f.release)
			if tc.openBefore {
				if err := f.writes.Open(context.Background(), env, 1, f.namespaces...); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.apply(t); err != nil {
				t.Fatal(err)
			}
			tc.check(t, f)
			mu.Lock()
			defer mu.Unlock()
			if writes == 0 {
				t.Fatal("the pass wrote nothing in the environment")
			}
			if unheldAtWrite != nil {
				t.Fatalf("a write was sent while namespaces had no hold: %v", unheldAtWrite)
			}
			if u := f.unheld(t); len(u) > 0 {
				t.Fatalf("namespaces left without a hold: %v", u)
			}
			rec, err := f.writes.Get(context.Background(), env)
			if err != nil {
				t.Fatal(err)
			}
			got, want := slices.Sorted(slices.Values(rec.Namespaces)), slices.Sorted(slices.Values(f.namespaces))
			if !slices.Equal(got, want) {
				t.Fatalf("the record holds namespaces %v, want the registration's %v", got, want)
			}
		})
	}
}

// A RoleBinding under the hold's name that is not the operator's hold stops the
// environment: the pass fails with ErrNotHeld and writes nothing in it. So does a hold being
// released, which no longer keeps the namespace.
func TestABindingThatIsNotTheOperatorsHoldStopsTheEnvironment(t *testing.T) {
	cases := map[string]struct {
		finalizers []string
		subject    rbacv1.Subject
		released   bool
	}{
		"without the hold's finalizer": {subject: effectsSubject},
		"bound to another subject": {finalizers: []string{barrier.HoldFinalizer},
			subject: rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone-else"}},
		"a hold being released": {finalizers: []string{barrier.HoldFinalizer}, subject: effectsSubject, released: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var f *effectsFixture
			var mu sync.Mutex
			var sent []string
			f = effectsFor(t, faults{runNamespace: true, refuse: func(req *http.Request) error {
				if f != nil && f.isEnvironmentWrite(req) {
					mu.Lock()
					sent = append(sent, req.Method+" "+req.URL.Path)
					mu.Unlock()
				}
				return nil
			}})
			binding := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Namespace: f.namespaces[1], Name: barrier.HoldName, Finalizers: tc.finalizers},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
				Subjects:   []rbacv1.Subject{tc.subject},
			}
			if err := admin.Create(ctx, binding); err != nil {
				t.Fatal(err)
			}
			if tc.released {
				if err := admin.Delete(ctx, binding); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					b := &rbacv1.RoleBinding{}
					if err := admin.Get(ctx, client.ObjectKeyFromObject(binding), b); err == nil {
						b.Finalizers = nil
						_ = admin.Update(ctx, b)
					}
				})
			}
			if err := f.apply(t); !errors.Is(err, barrier.ErrNotHeld) {
				t.Fatalf("apply answered %v, want ErrNotHeld", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(sent) > 0 {
				t.Fatalf("writes sent in an environment with a namespace not held: %v", sent)
			}
		})
	}
}

// A record opened with fewer namespaces than the registration now authorizes is not widened:
// the pass fails with ErrRecordNamespaces and writes nothing in the environment, since a
// write in a namespace off the record would never be looked for by the absence proof.
func TestARecordOfOtherNamespacesIsNotWidened(t *testing.T) {
	var f *effectsFixture
	var mu sync.Mutex
	var sent []string
	f = effectsFor(t, faults{runNamespace: true, refuse: func(req *http.Request) error {
		if f != nil && (f.isEnvironmentWrite(req) || strings.Contains(req.URL.Path, "/rolebindings")) && req.Method != http.MethodGet {
			mu.Lock()
			sent = append(sent, req.Method+" "+req.URL.Path)
			mu.Unlock()
		}
		return nil
	}})
	if err := f.writes.Open(context.Background(), releaseapply.Environment(f.release), 1, f.namespaces[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.apply(t); !errors.Is(err, releaseapply.ErrRecordNamespaces) {
		t.Fatalf("apply answered %v, want ErrRecordNamespaces", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) > 0 {
		t.Fatalf("writes sent in an environment whose record is not the registration's: %v", sent)
	}
}
