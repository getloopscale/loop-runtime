// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// stableManager is the manager that holds the operator's fields at rest.
const stableManager = "loop-cell-operator"

// desired is a ConfigMap the operator applies, with the data it sets.
func desired(env, name string, data map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": env, "name": name}, "data": data}}
	return u
}

func liveConfigMap(t *testing.T, env, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: env, Name: name}, u); err != nil {
		t.Fatal(err)
	}
	return u
}

// atRest fails unless no entry of a barrier attempt is left on the object and the stable
// manager holds the operator's fields by apply.
func atRest(t *testing.T, live *unstructured.Unstructured) {
	t.Helper()
	stable := false
	for _, e := range live.GetManagedFields() {
		if strings.HasPrefix(e.Manager, "barrier/") {
			t.Errorf("entry %s (%s) of a barrier attempt is left on %s", e.Manager, e.Operation, live.GetName())
		}
		if e.Manager == stableManager {
			stable = e.Operation == metav1.ManagedFieldsOperationApply
		}
	}
	if !stable {
		t.Errorf("managedFields %v: the stable manager holds no entry by apply", managers(live))
	}
}

func managers(live *unstructured.Unstructured) []string {
	var out []string
	for _, e := range live.GetManagedFields() {
		out = append(out, e.Manager+":"+string(e.Operation))
	}
	return out
}

// An apply as the stable manager releases what the next revision omits, and leaves no
// entry of its attempts: the create and the update both end with the stable manager.
func TestApplyReleasesWhatTheRevisionOmits(t *testing.T) {
	env := environment(t, "apply-release")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1", "b": "2"}), stableManager); err != nil {
		t.Fatalf("create by apply: %v", err)
	}
	atRest(t, liveConfigMap(t, env, "cm"))
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatalf("apply of the next revision: %v", err)
	}
	live := liveConfigMap(t, env, "cm")
	if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data["b"] != "" || data["a"] != "1" {
		t.Fatalf("data %v, want a kept and b released", data)
	}
	atRest(t, live)
	if r := record(t, env); len(r.Pending) != 0 {
		t.Fatalf("attempts left pending: %+v", r.Pending)
	}
}

// Another writer's field stays its own: an apply that omits it keeps it, and an apply that
// sets it conflicts, changes nothing and leaves no entry of its attempt.
func TestApplyKeepsAnotherWritersField(t *testing.T) {
	env := environment(t, "apply-other")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	other := desired(env, "cm", map[string]any{"x": "theirs"})
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2"}), stableManager); err != nil {
		t.Fatalf("apply that omits the other writer's field: %v", err)
	}
	if data, _, _ := unstructured.NestedStringMap(liveConfigMap(t, env, "cm").Object, "data"); data["x"] != "theirs" || data["a"] != "2" {
		t.Fatalf("data %v, want x kept and a applied", data)
	}
	_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2", "x": "ours"}), stableManager)
	if !errors.Is(err, barrier.ErrApplyConflict) || !errors.Is(err, barrier.ErrFieldOwned) {
		t.Fatalf("apply of the other writer's field: %v, want ErrApplyConflict and ErrFieldOwned", err)
	}
	live := liveConfigMap(t, env, "cm")
	if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data["x"] != "theirs" {
		t.Fatalf("data %v, want x left to the other writer", data)
	}
	atRest(t, live)
}

// The rename of the stable entry is conditional on the resourceVersion read: an object that
// moved after the read refuses it, and the apply goes back to its caller without writing.
func TestApplyRenameIsConditionalOnTheRead(t *testing.T) {
	env := environment(t, "apply-moved")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	moved := false
	w.Client = hookedClient{Client: w.Client, before: func() {
		if moved {
			return
		}
		moved = true
		other := desired(env, "cm", map[string]any{"y": "moved"})
		if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
			t.Error(err)
		}
	}}
	_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2"}), stableManager)
	if !errors.Is(err, barrier.ErrApplyConflict) || errors.Is(err, barrier.ErrFieldOwned) {
		t.Fatalf("apply after the object moved: %v, want ErrApplyConflict and no ErrFieldOwned", err)
	}
	live := liveConfigMap(t, env, "cm")
	if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data["a"] != "1" || data["y"] != "moved" {
		t.Fatalf("data %v, want the other write and not the operator's", data)
	}
	atRest(t, live)
}

// childEnv names, in a child process of the test binary, the JSON of the apply it runs and
// the request after whose answer it stops (childRun).
const childEnv = "BARRIER_APPLY_CHILD"

// childRun is what a child process does: Apply as the operator, on the control plane and
// with the fixture of the process that started it, and exit with code childStopped right
// after the API server answers the request StopAfter names.
type childRun struct {
	ControlPlane sharedControlPlane
	Environment  string
	Name         string
	Data         map[string]any
	// StopAfter is the method of the request on the ConfigMap after whose answer the
	// process stops: POST (the create), PUT (a rename) or PATCH (the apply).
	StopAfter string
}

const childStopped = 3

// stopTransport ends the process once the API server answered the request it waits for:
// the answer is stored, and nothing after it runs.
type stopTransport struct {
	next             http.RoundTripper
	method, resource string
}

func (s stopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(req)
	if err == nil && resp.StatusCode/100 == 2 && req.URL.Query().Get("dryRun") == "" && req.Method == s.method && strings.Contains(req.URL.Path, s.resource) {
		os.Exit(childStopped)
	}
	return resp, err
}

func runChild() (int, error) {
	var c childRun
	if err := json.Unmarshal([]byte(os.Getenv(childEnv)), &c); err != nil {
		return 2, err
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 2, err
	}
	if err := useControlPlane(c.ControlPlane); err != nil {
		return 2, err
	}
	operatorCfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return stopTransport{next: rt, method: c.StopAfter, resource: "/namespaces/" + c.Environment + "/configmaps"}
	})
	cl, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		return 2, err
	}
	w := &barrier.Writer{Client: cl, Environment: c.Environment, Generation: 1,
		Record: &barrier.Store{Client: cl, Namespace: platformNamespace, Exempt: harnessExempt()}}
	if _, err := w.Apply(context.Background(), desired(c.Environment, c.Name, c.Data), stableManager); err != nil {
		return 1, err
	}
	return 0, nil
}

// stopAfter runs Apply in a child process that stops right after the answer to the request
// method names, as an operator process killed between two steps.
func stopAfter(t *testing.T, env, name string, data map[string]any, method string) {
	t.Helper()
	spec := controlPlane
	spec.FixtureID = fixtureID
	run, err := json.Marshal(childRun{ControlPlane: spec, Environment: env, Name: name, Data: data, StopAfter: method})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec // G204: this test binary, run as a child
	cmd.Env = append(os.Environ(), childEnv+"="+string(run))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != childStopped {
		t.Fatalf("the child did not stop after %s: %v\n%s", method, err, out)
	}
}

// An operator process stopped between two steps of an apply leaves an entry of an attempt
// on the object. The next process resolves the attempts the record holds open from their
// evidence, then hands every entry of a resolved attempt back to the stable manager: the
// object ends at rest, with what was stored.
func TestRecoveryHandsBackWhatAStoppedProcessLeft(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		existing     bool
		want         string
	}{
		{"stopped after the create", http.MethodPost, false, "2"},
		{"stopped after the rename", http.MethodPut, true, "1"},
		{"stopped after the apply", http.MethodPatch, true, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment(t, "apply-stop")
			ctx := context.Background()
			w := writer(t, env)
			if tc.existing {
				if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1", "b": "1"}), stableManager); err != nil {
					t.Fatal(err)
				}
			}
			stopAfter(t, env, "cm", map[string]any{"a": "2"}, tc.method)
			if held := managers(liveConfigMap(t, env, "cm")); !slices.ContainsFunc(held, func(m string) bool { return strings.HasPrefix(m, "barrier/") }) {
				t.Fatalf("managedFields %v: the stopped process left no entry of an attempt", held)
			}
			// The stopped request's attempt is still open: the record admitted it and nothing
			// resolved it, so the recovery has to.
			if pending := pendingFor(t, env, "cm"); len(pending) == 0 {
				t.Fatal("the stopped process left no open attempt on cm")
			}
			open, err := w.ResolvePending(ctx)
			if err != nil || len(open) != 0 {
				t.Fatalf("attempts left open: %+v (%v)", open, err)
			}
			if err := w.HandBack(ctx, desired(env, "cm", nil), stableManager); err != nil {
				t.Fatalf("hand back: %v", err)
			}
			live := liveConfigMap(t, env, "cm")
			atRest(t, live)
			data, _, _ := unstructured.NestedStringMap(live.Object, "data")
			if data["a"] != tc.want {
				t.Fatalf("data %v, want a=%s as stored before the stop", data, tc.want)
			}
			if tc.want == "2" && data["b"] != "" {
				t.Fatalf("data %v, want b released by the stored apply", data)
			}
		})
	}
}

// afterUpdate runs a function once an update has its answer.
type afterUpdate struct {
	client.Client
	after func()
}

func (c afterUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	err := c.Client.Update(ctx, obj, opts...)
	if c.after != nil {
		c.after()
	}
	return err
}

// The apply is conditional on the resourceVersion the rename returned: a write between the
// two refuses it, and the attempt's entry still goes back to the stable manager.
func TestApplyIsConditionalOnTheRename(t *testing.T) {
	env := environment(t, "apply-between")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	moved := false
	w.Client = afterUpdate{Client: w.Client, after: func() {
		if moved {
			return
		}
		moved = true
		other := desired(env, "cm", map[string]any{"y": "between"})
		if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
			t.Error(err)
		}
	}}
	_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2"}), stableManager)
	if !errors.Is(err, barrier.ErrApplyConflict) || errors.Is(err, barrier.ErrFieldOwned) {
		t.Fatalf("apply after a write between the rename and the apply: %v, want ErrApplyConflict and no ErrFieldOwned", err)
	}
	live := liveConfigMap(t, env, "cm")
	if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data["a"] != "1" || data["y"] != "between" {
		t.Fatalf("data %v, want the write between and not the operator's", data)
	}
	atRest(t, live)
}

// A hand back limited to one attempt moves that attempt's entry alone to the manager named,
// and leaves another resolved attempt's entry for its own writer's hand back: a certifying
// write hands its fields to a manager of its own without taking the fields of an apply whose
// hand back did not finish.
func TestHandBackOfOneAttemptLeavesTheOthers(t *testing.T) {
	env := environment(t, "apply-one")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	mine, other := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	for id, field := range map[string]string{mine: "b", other: "c"} {
		left := desired(env, "cm", map[string]any{field: "left"})
		if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(left), client.FieldOwner(barrier.FieldManager(1, id))); err != nil {
			t.Fatal(err)
		}
	}
	const own = "own-writer"
	if err := w.HandBack(ctx, desired(env, "cm", nil), own, barrier.OnlyAttempt(mine)); err != nil {
		t.Fatalf("hand back: %v", err)
	}
	live := liveConfigMap(t, env, "cm")
	got := map[string]bool{}
	for _, e := range live.GetManagedFields() {
		got[e.Manager] = true
	}
	if !got[own] || got[barrier.FieldManager(1, mine)] || !got[barrier.FieldManager(1, other)] || !got[stableManager] {
		t.Fatalf("managedFields %v: want %s for the attempt handed back, the other attempt's entry left, and %s untouched", managers(live), own, stableManager)
	}
}

// An entry a resolved attempt left beside the stable manager's goes back into it: one entry
// of the stable manager holds both sets of fields, and the next apply releases what it omits.
func TestHandBackMergesIntoTheStableEntry(t *testing.T) {
	env := environment(t, "apply-merge")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	// An attempt the record never held (resolved long ago) left its entry on field b.
	left := desired(env, "cm", map[string]any{"b": "left"})
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(left), client.FieldOwner(barrier.FieldManager(1, "0123456789abcdef0123456789abcdef"))); err != nil {
		t.Fatal(err)
	}
	if err := w.HandBack(ctx, desired(env, "cm", nil), stableManager); err != nil {
		t.Fatalf("hand back: %v", err)
	}
	live := liveConfigMap(t, env, "cm")
	atRest(t, live)
	stable := 0
	for _, e := range live.GetManagedFields() {
		if e.Manager == stableManager {
			stable++
		}
	}
	if stable != 1 {
		t.Fatalf("managedFields %v: want one entry of the stable manager", managers(live))
	}
	// The stable manager holds both a and b: a revision that keeps b alone releases a.
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"b": "left"}), stableManager); err != nil {
		t.Fatal(err)
	}
	if data, _, _ := unstructured.NestedStringMap(liveConfigMap(t, env, "cm").Object, "data"); data["a"] != "" || data["b"] != "left" {
		t.Fatalf("data %v, want a released by the apply that omits it and b kept", data)
	}
}

// An apply while an attempt the record holds open has its entry on the object is refused:
// that attempt's write may still be stored, and its fields are not the stable manager's.
func TestApplyWaitsForAnOpenAttempt(t *testing.T) {
	env := environment(t, "apply-open")
	ctx := context.Background()
	w := writer(t, env)
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1", "b": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	stopAfter(t, env, "cm", map[string]any{"a": "1", "b": "1", "c": "1"}, http.MethodPatch)
	before := liveConfigMap(t, env, "cm")
	_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager)
	if !errors.Is(err, barrier.ErrAttemptPending) {
		t.Fatalf("apply with an open attempt on the object: %v, want ErrAttemptPending", err)
	}
	if after := liveConfigMap(t, env, "cm"); after.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatalf("the refused apply wrote: resourceVersion %s, then %s", before.GetResourceVersion(), after.GetResourceVersion())
	}
}

// movingClient moves the object before each update once an apply was stored, up to moves
// times: the hand backs after the apply find it moved.
type movingClient struct {
	client.Client
	applied *bool
	moves   *int
	move    func()
}

func (c movingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	err := c.Client.Apply(ctx, obj, opts...)
	dry := false
	for _, o := range opts {
		if o == client.DryRunAll {
			dry = true
		}
	}
	if err == nil && !dry {
		*c.applied = true
	}
	return err
}

func (c movingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if *c.applied && *c.moves > 0 {
		*c.moves--
		c.move()
	}
	return c.Client.Update(ctx, obj, opts...)
}

// After a stored apply, a hand back the object keeps moving under is not a conflict of the
// apply: what the apply stored stays, the error says the entries are still there, and the
// next hand back returns them. Two moves still end in the third hand back.
func TestHandBackAfterAStoredApply(t *testing.T) {
	for _, tc := range []struct {
		name    string
		moves   int
		pending bool
	}{
		{"moved under every hand back", 3, true},
		{"moved under two hand backs", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment(t, "apply-moved")
			ctx := context.Background()
			w := writer(t, env)
			if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
				t.Fatal(err)
			}
			applied, moves, n := false, tc.moves, 0
			w.Client = movingClient{Client: w.Client, applied: &applied, moves: &moves, move: func() {
				n++
				other := desired(env, "cm", map[string]any{"y": fmt.Sprint(n)})
				if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
					t.Error(err)
				}
			}}
			_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2"}), stableManager)
			if errors.Is(err, barrier.ErrApplyConflict) {
				t.Fatalf("apply stored, then hand backs on a moving object: %v, want no ErrApplyConflict", err)
			}
			if tc.pending != errors.Is(err, barrier.ErrHandBackIncomplete) {
				t.Fatalf("apply: %v, want ErrHandBackIncomplete %v", err, tc.pending)
			}
			if !tc.pending {
				// The third hand back stored: the apply ends at rest, with no error.
				if err != nil {
					t.Fatalf("apply after two moves: %v, want nil", err)
				}
				atRest(t, liveConfigMap(t, env, "cm"))
			}
			if data, _, _ := unstructured.NestedStringMap(liveConfigMap(t, env, "cm").Object, "data"); data["a"] != "2" {
				t.Fatalf("data %v, want the apply stored", data)
			}
			if err := w.HandBack(ctx, desired(env, "cm", nil), stableManager); err != nil {
				t.Fatal(err)
			}
			atRest(t, liveConfigMap(t, env, "cm"))
		})
	}
}

// An apply of what the object already holds sends no attempt: a lost answer to a write that
// stores nothing would leave no evidence, since the object would not move.
func TestApplyOfWhatIsStoredSendsNothing(t *testing.T) {
	env := environment(t, "apply-same")
	ctx := context.Background()
	w := writer(t, env)
	// The create records ownership as a create does (the data map itself included); the
	// first apply on the existing object stores the field set an apply records. From then on
	// the object holds what the apply sets.
	for range 2 {
		if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
			t.Fatal(err)
		}
	}
	before := liveConfigMap(t, env, "cm")
	id, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager)
	if err != nil || id != "" {
		after, _ := json.Marshal(liveConfigMap(t, env, "cm").Object)
		was, _ := json.Marshal(before.Object)
		t.Fatalf("apply of what is stored: attempt %q, %v; want none\nbefore: %s\nafter:  %s", id, err, was, after)
	}
	if after := liveConfigMap(t, env, "cm"); after.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatalf("resourceVersion %s, then %s: want no write", before.GetResourceVersion(), after.GetResourceVersion())
	}
}

// An apply whose only change is a finalizer it drops is the attempt's write: the barrier
// admits it on the record's generation, and refuses it once the generation moved.
func TestApplyThatOnlyDropsAFinalizerGoesThroughTheRecord(t *testing.T) {
	env := environment(t, "apply-finalizer")
	ctx := context.Background()
	w := writer(t, env)
	held := desired(env, "cm", map[string]any{"a": "1"})
	held.SetFinalizers([]string{"example.io/kept"})
	if _, err := w.Apply(ctx, held, stableManager); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		live := liveConfigMap(t, env, "cm")
		live.SetFinalizers(nil)
		if err := admin.Update(context.Background(), live); err != nil {
			t.Errorf("drop the test's finalizer: %v", err)
		}
	})
	// On the record's generation the drop is stored: it names its attempt, so it goes through
	// the record and not the check of a removal that names none (#1528).
	dropped := desired(env, "cm-dropped", map[string]any{"a": "1"})
	dropped.SetFinalizers([]string{"example.io/dropped"})
	if _, err := w.Apply(ctx, dropped, stableManager); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Apply(ctx, desired(env, "cm-dropped", map[string]any{"a": "1"}), stableManager); err != nil {
		t.Fatalf("the apply that drops a finalizer on the record's generation: %v", err)
	}
	if f := liveConfigMap(t, env, "cm-dropped").GetFinalizers(); len(f) != 0 {
		t.Fatalf("finalizers %v after the apply that drops them on the record's generation", f)
	}
	advanced := false
	w.Client = afterUpdate{Client: w.Client, after: func() {
		if advanced {
			return
		}
		advanced = true
		if err := adminStore().Advance(ctx, env, 2); err != nil {
			t.Error(err)
		}
	}}
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err == nil {
		t.Fatal("the apply at generation 1 after the record moved to 2 was stored")
	}
	if f := liveConfigMap(t, env, "cm").GetFinalizers(); !slices.Contains(f, "example.io/kept") {
		t.Fatalf("finalizers %v: the refused apply dropped one", f)
	}
}

// countingClient counts the updates sent through it.
type countingClient struct {
	client.Client
	updates *int
}

func (c countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	*c.updates++
	return c.Client.Update(ctx, obj, opts...)
}

// On an object the stable manager holds nothing of, there is nothing to rename: the apply
// goes conditional on the version read, and only the hand back that follows is an update.
// A rename that moved nothing would store an identical object, and a lost answer to it
// would leave no evidence. A process stopped right after that apply is recovered like any.
func TestApplyWithoutAStableEntrySendsNoRename(t *testing.T) {
	env := environment(t, "apply-unowned")
	ctx := context.Background()
	other := desired(env, "cm", map[string]any{"a": "1"})
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
		t.Fatal(err)
	}
	w := writer(t, env)
	updates := 0
	w.Client = countingClient{Client: w.Client, updates: &updates}
	if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"b": "1"}), stableManager); err != nil {
		t.Fatal(err)
	}
	if updates != 1 {
		t.Fatalf("%d updates, want the apply's update alone (the hand back)", updates)
	}
	atRest(t, liveConfigMap(t, env, "cm"))

	stopped := environment(t, "apply-unowned-stop")
	other = desired(stopped, "cm", map[string]any{"a": "1"})
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
		t.Fatal(err)
	}
	stopAfter(t, stopped, "cm", map[string]any{"b": "1"}, http.MethodPatch)
	ws := writer(t, stopped)
	if open, err := ws.ResolvePending(ctx); err != nil || len(open) != 0 {
		t.Fatalf("attempts left open: %+v (%v)", open, err)
	}
	if err := ws.HandBack(ctx, desired(stopped, "cm", nil), stableManager); err != nil {
		t.Fatal(err)
	}
	atRest(t, liveConfigMap(t, stopped, "cm"))
}

// errRecordDown is the failure recordFailing gives the writes of the record.
var errRecordDown = errors.New("the record is not writable")

// recordFailing fails the next *armed writes of the record named name: the resolution of an
// attempt on its definite answer does not reach the record.
type recordFailing struct {
	client.Client
	name  string
	armed *int
}

func (c recordFailing) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if obj.GetName() == c.name && *c.armed > 0 {
		*c.armed--
		return errRecordDown
	}
	return c.Client.Update(ctx, obj, opts...)
}

// racingClient runs before ahead of every CREATE.
type racingClient struct {
	client.Client
	before func()
}

func (c racingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.before()
	return c.Client.Create(ctx, obj, opts...)
}

// A CREATE that loses the race for its name is answered 409 with another object's UID: only
// that answer ends the attempt, no read can. When the resolution on it fails, the error of
// the apply still carries the answer and the record's failure, so the caller can resolve it.
func TestApplyThatLosesACreateRaceKeepsItsAnswer(t *testing.T) {
	env := environment(t, "apply-create-race")
	ctx := context.Background()
	w := writer(t, env)
	armed := 0
	w.Record.Client = recordFailing{Client: w.Record.Client, name: barrier.Name(env), armed: &armed}
	w.Client = racingClient{Client: w.Client, before: func() {
		if err := admin.Create(ctx, desired(env, "cm", map[string]any{"x": "1"})); err != nil {
			t.Error(err)
		}
		armed = 1
	}}
	id, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager)
	if !errors.Is(err, barrier.ErrApplyConflict) || !apierrors.IsAlreadyExists(err) || !errors.Is(err, errRecordDown) {
		t.Fatalf("apply that lost the race: %v; want ErrApplyConflict with the 409 and the record's failure", err)
	}
	ev, ok := barrier.FromAnswer(id, err)
	if !ok {
		t.Fatalf("no evidence in the apply's error %v", err)
	}
	if err := w.Record.Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	if p := pendingFor(t, env, "cm"); len(p) != 0 {
		t.Fatalf("pending after the answer was resolved: %+v", p)
	}
}

// conflictingClient makes the first update after a stored apply lose a race it was admitted
// in: the update is held at admission, after the barrier recorded it, while move writes the
// object; released, the API server finds the object moved and answers 409.
type conflictingClient struct {
	client.Client
	t       *testing.T
	env     string
	applied *bool
	once    *sync.Once
	move    func()
}

func (c conflictingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	err := c.Client.Apply(ctx, obj, opts...)
	if err == nil && !slices.Contains(opts, client.ApplyOption(client.DryRunAll)) {
		*c.applied = true
	}
	return err
}

func (c conflictingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if !*c.applied {
		return c.Client.Update(ctx, obj, opts...)
	}
	err := error(nil)
	held := false
	c.once.Do(func() {
		held = true
		reached, release := holdCreate(c.t, obj.GetName())
		answer := make(chan error, 1)
		go func() { answer <- c.Client.Update(ctx, obj, opts...) }()
		wait(c.t, "the hand back to reach the hold", reached)
		waitFor(c.t, "the barrier to record the hand back", func() bool { return len(pendingFor(c.t, c.env, obj.GetName())) == 1 })
		c.move()
		release()
		err = <-answer
	})
	if held {
		return err
	}
	return c.Client.Update(ctx, obj, opts...)
}

// A hand back refused on a conflict whose resolution failed leaves its attempt open: the
// apply reports the record's failure instead of handing back again over it, and the next
// recovery ends the attempt and returns the entries. Both ways in: after a rename, and an
// apply alone where the stable manager held nothing.
func TestHandBackConflictWhoseResolutionFailsIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stable bool
	}{{"after a rename", true}, {"after an apply alone", false}} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment(t, "apply-back-unresolved")
			ctx := context.Background()
			w := writer(t, env)
			if tc.stable {
				if _, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "1"}), stableManager); err != nil {
					t.Fatal(err)
				}
			} else if err := admin.Create(ctx, desired(env, "cm", map[string]any{"x": "1"})); err != nil {
				t.Fatal(err)
			}
			armed := 0
			w.Record.Client = recordFailing{Client: w.Record.Client, name: barrier.Name(env), armed: &armed}
			applied := false
			w.Client = conflictingClient{Client: w.Client, t: t, env: env, applied: &applied, once: &sync.Once{}, move: func() {
				other := desired(env, "cm", map[string]any{"y": "1"})
				if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(other), client.FieldOwner("other-writer")); err != nil {
					t.Error(err)
				}
				armed = 1
			}}
			_, err := w.Apply(ctx, desired(env, "cm", map[string]any{"a": "2"}), stableManager)
			if !errors.Is(err, errRecordDown) {
				t.Fatalf("apply whose hand back conflict was not resolved: %v, want the record's failure", err)
			}
			if _, err := w.ResolvePending(ctx); err != nil {
				t.Fatal(err)
			}
			if p := pendingFor(t, env, "cm"); len(p) != 0 {
				t.Fatalf("pending after recovery: %+v", p)
			}
			if err := w.HandBack(ctx, desired(env, "cm", nil), stableManager); err != nil {
				t.Fatal(err)
			}
			atRest(t, liveConfigMap(t, env, "cm"))
		})
	}
}

// errNotOurs is what the check of TestApplyRefusesWhatItsCheckRefuses answers.
var errNotOurs = errors.New("the object is not ours")

// An apply whose check refuses the object as it reads it sends nothing: no rename, no apply,
// no attempt, and the object keeps what it held. The check sees the object of the read the
// writes would be conditional on.
func TestApplyRefusesWhatItsCheckRefuses(t *testing.T) {
	env := environment(t, "apply-check")
	ctx := context.Background()
	foreign := desired(env, "cm", map[string]any{"a": "foreign"})
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	var seen string
	check := barrier.Expect(func(live *unstructured.Unstructured) error {
		seen = live.GetResourceVersion()
		return errNotOurs
	})
	id, err := writer(t, env).Apply(ctx, desired(env, "cm", map[string]any{"a": "ours"}), stableManager, check)
	if !errors.Is(err, errNotOurs) || id != "" {
		t.Fatalf("apply over an object the check refuses: attempt %q, %v; want no attempt and the check's error", id, err)
	}
	live := liveConfigMap(t, env, "cm")
	if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data["a"] != "foreign" || live.GetResourceVersion() != foreign.GetResourceVersion() {
		t.Fatalf("data %v at %s, want the foreign object untouched at %s", data, live.GetResourceVersion(), foreign.GetResourceVersion())
	}
	if seen != foreign.GetResourceVersion() {
		t.Errorf("the check saw resourceVersion %q, want the read's %s", seen, foreign.GetResourceVersion())
	}
	if r := record(t, env); len(r.Pending) != 0 || slices.ContainsFunc(r.Resources, func(g barrier.Resource) bool { return g.Resource == "configmaps" }) {
		t.Fatalf("record %+v, want no attempt admitted and no ConfigMap written", r)
	}
}

// A hand back with a check reads the object before it writes, and refuses one the check
// refuses: the entries a resolved attempt left on it stay where they are.
func TestHandBackRefusesWhatItsCheckRefuses(t *testing.T) {
	env := environment(t, "handback-check")
	ctx := context.Background()
	w := writer(t, env)
	id, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	// An entry of an attempt the record does not hold: one that was resolved.
	left := desired(env, "cm", map[string]any{"a": "1"})
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(left), client.FieldOwner(barrier.FieldManager(1, id))); err != nil {
		t.Fatal(err)
	}
	before := liveConfigMap(t, env, "cm")
	err = w.HandBack(ctx, desired(env, "cm", nil), stableManager, barrier.Expect(func(*unstructured.Unstructured) error { return errNotOurs }))
	if !errors.Is(err, errNotOurs) {
		t.Fatalf("hand back over an object the check refuses: %v, want the check's error", err)
	}
	if after := liveConfigMap(t, env, "cm"); after.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatalf("the hand back wrote the object (%s to %s): %v", before.GetResourceVersion(), after.GetResourceVersion(), managers(after))
	}
}
