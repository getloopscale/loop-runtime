// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// addedQueue is the controller's queue as a test sees it: it records each request the watch
// adds and hands none to a worker (Get waits on the inner queue, which holds nothing, until
// the manager stops), so no pass runs and every add is the watch's own.
type addedQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added chan reconcile.Request
}

func (q *addedQueue) Add(r reconcile.Request)                       { q.added <- r }
func (q *addedQueue) AddRateLimited(r reconcile.Request)            { q.added <- r }
func (q *addedQueue) AddAfter(r reconcile.Request, _ time.Duration) { q.added <- r }
func (q *addedQueue) next(t *testing.T, what string) reconcile.Request {
	t.Helper()
	select {
	case r := <-q.added:
		return r
	case <-time.After(time.Minute):
		// Fails a hang only: the watch delivers in milliseconds.
		t.Fatalf("%s: the watch added nothing", what)
		return reconcile.Request{}
	}
}

// handlerCache is the manager's cache, and it hands the test each handler the controller
// registers on the releases' informer, so the test can deliver updates to that handler itself.
type handlerCache struct {
	cache.Cache
	handlers chan toolscache.ResourceEventHandler
}

func (c *handlerCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	i, err := c.Cache.GetInformer(ctx, obj, opts...)
	if err != nil {
		return nil, err
	}
	if _, release := obj.(*loopruntimev1.EnvironmentRelease); !release {
		return i, nil
	}
	return &handlerInformer{Informer: i, handlers: c.handlers}, nil
}

type handlerInformer struct {
	cache.Informer
	handlers chan toolscache.ResourceEventHandler
}

func (i *handlerInformer) AddEventHandlerWithOptions(h toolscache.ResourceEventHandler, opts toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.handlers <- h
	return i.Informer.AddEventHandlerWithOptions(h, opts)
}

// The handler SetupWithManager registers on the releases' informer, with its predicates, adds
// no release to the queue for a status-only update and adds it for a change of its labels.
// The test delivers each update to that handler itself and counts the adds after it returns:
// the handler filters and adds on the caller's goroutine, so the count depends on nothing the
// informer does in its own time. The updates are of a release in a namespace the manager does
// not watch, so the informer never delivers them too.
func TestTheWatchAddsNoReleaseForAStatusOnlyUpdate(t *testing.T) {
	watched := newRelease(t, 1, 1, "snapshot-1")
	q := &addedQueue{added: make(chan reconcile.Request, 64)}
	handlers := make(chan toolscache.ResourceEventHandler, 4)
	var once sync.Once
	mgr, err := manager.New(adminConfig, manager.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{watched.Namespace: {}}},
		NewCache: func(cfg *rest.Config, opts cache.Options) (cache.Cache, error) {
			c, err := cache.New(cfg, opts)
			if err != nil {
				return nil, err
			}
			return &handlerCache{Cache: c, handlers: handlers}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := controller.Options{NewQueue: func(string, workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
		once.Do(func() {
			q.TypedRateLimitingInterface = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		})
		return q
	}}
	if err := reconciler(t, admin, admin, &recorder{}).SetupWithOptions(mgr, opts); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(run) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the manager: %v", err)
		}
	})
	// The release listed at start reaches the queue through the handler, so the handler was
	// registered before it.
	if got := q.next(t, "the release listed at start"); got.NamespacedName != client.ObjectKeyFromObject(watched) {
		t.Fatalf("the watch added %v at start, want %v", got, client.ObjectKeyFromObject(watched))
	}
	var handler toolscache.ResourceEventHandler
	select {
	case handler = <-handlers:
	default:
		t.Fatal("the controller added the release listed at start through no handler of the releases' informer")
	}
	if len(handlers) != 0 {
		t.Fatalf("the controller registered %d more handlers on the releases' informer, want one", len(handlers))
	}

	// Two updates the API server made, of a release the manager does not watch.
	ctx := context.Background()
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	before := read(t, key)
	held := before.DeepCopy()
	patch := client.MergeFrom(held.DeepCopy())
	meta.SetStatusCondition(&held.Status.Conditions, metav1.Condition{
		Type: "example.test/Other", Status: metav1.ConditionTrue, Reason: "Other", ObservedGeneration: held.Generation,
	})
	if err := admin.Status().Patch(ctx, held, patch, client.FieldOwner("example-other-writer")); err != nil {
		t.Fatalf("another writer's condition: %v", err)
	}
	statusWritten := read(t, key)
	labelled := statusWritten.DeepCopy()
	patch = client.MergeFrom(labelled.DeepCopy())
	labelled.Labels = map[string]string{"example.test/changed": "true"}
	if err := admin.Patch(ctx, labelled, patch); err != nil {
		t.Fatalf("label the release: %v", err)
	}
	labelled = read(t, key)
	if before.ResourceVersion == statusWritten.ResourceVersion || statusWritten.ResourceVersion == labelled.ResourceVersion {
		t.Fatalf("resource versions %s, %s, %s: an update stored nothing", before.ResourceVersion, statusWritten.ResourceVersion, labelled.ResourceVersion)
	}

	handler.OnUpdate(before, statusWritten)
	if n := len(q.added); n != 0 {
		t.Fatalf("the handler added %d requests for another writer's condition: a status-only update was added", n)
	}
	handler.OnUpdate(statusWritten, labelled)
	if n := len(q.added); n != 1 {
		t.Fatalf("the handler added %d requests for a change of the labels, want 1", n)
	}
	if got := <-q.added; got.NamespacedName != key {
		t.Fatalf("the handler added %v for the change of the labels, want %v", got, key)
	}
}

// ReleaseChanged, on updates the API server made, drops those that change only the status (the
// operator's own write and another writer's condition) and lets through a change of the spec,
// the labels, the annotations, the finalizers, and the mark of deletion.
func TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	ctx := context.Background()
	filter := releaseapply.ReleaseChanged()
	update := func(what string, want bool, change func(*loopruntimev1.EnvironmentRelease) error) {
		t.Helper()
		before := read(t, key)
		if err := change(before.DeepCopy()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		after := read(t, key)
		if after.ResourceVersion == before.ResourceVersion {
			t.Fatalf("%s stored nothing: the case tests no update", what)
		}
		if got := filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}); got != want {
			t.Errorf("ReleaseChanged of the update by %s = %v, want %v", what, got, want)
		}
	}
	merge := func(c func(*loopruntimev1.EnvironmentRelease)) func(*loopruntimev1.EnvironmentRelease) error {
		return func(held *loopruntimev1.EnvironmentRelease) error {
			patch := client.MergeFrom(held.DeepCopy())
			c(held)
			return admin.Patch(ctx, held, patch)
		}
	}
	update("the finalizer", true, merge(func(h *loopruntimev1.EnvironmentRelease) {
		h.Finalizers = append(h.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer)
	}))
	update("the operator's status write", false, func(h *loopruntimev1.EnvironmentRelease) error {
		return releaseapply.RecordStatus(ctx, admin, h, releaseapply.Admit(h).Status)
	})
	update("another writer's condition", false, func(h *loopruntimev1.EnvironmentRelease) error {
		patch := client.MergeFrom(h.DeepCopy())
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{
			Type: "example.test/Other", Status: metav1.ConditionTrue, Reason: "Other", ObservedGeneration: h.Generation,
		})
		return admin.Status().Patch(ctx, h, patch, client.FieldOwner("example-other-writer"))
	})
	update("a label", true, merge(func(h *loopruntimev1.EnvironmentRelease) { h.Labels = map[string]string{"example.test/l": "1"} }))
	update("an annotation", true, merge(func(h *loopruntimev1.EnvironmentRelease) { h.Annotations = map[string]string{"example.test/a": "1"} }))
	update("a new revision", true, merge(func(h *loopruntimev1.EnvironmentRelease) {
		h.Spec.Revision, h.Spec.Snapshot = 2, []byte("snapshot-2")
	}))
	update("the deletion", true, func(h *loopruntimev1.EnvironmentRelease) error { return admin.Delete(ctx, h) })
}

// The one status update ReleaseChanged lets through is the outcome the delivery agent
// records: the operator confirms or gives up its candidate on it, and nothing else would
// queue the release.
func TestAnOutcomeTheAgentRecordsQueuesTheRelease(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	ctx := context.Background()
	before := read(t, key)
	held := before.DeepCopy()
	patch := client.MergeFrom(held.DeepCopy())
	held.Status.CandidateOutcome = &loopruntimev1.CandidateOutcome{Epoch: 1, Revision: 1, Outcome: loopruntimev1.CandidateSucceeded}
	if err := admin.Status().Patch(ctx, held, patch, client.FieldOwner("loop-runtime-delivery-agent")); err != nil {
		t.Fatal(err)
	}
	after := read(t, key)
	if !releaseapply.ReleaseChanged().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("ReleaseChanged dropped the update that recorded the candidate's outcome")
	}
	if releaseapply.ReleaseChanged().Update(event.UpdateEvent{ObjectOld: after, ObjectNew: after.DeepCopy()}) {
		t.Fatal("ReleaseChanged let through an update with the same outcome")
	}
}

// The operator's status write leaves the outcome the agent recorded to the agent: it sends
// no candidateOutcome, so it never shares the field's ownership and keeps it when it writes.
func TestTheOperatorNeverWritesTheAgentsOutcome(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	ctx := context.Background()
	held := read(t, key)
	patch := client.MergeFrom(held.DeepCopy())
	want := loopruntimev1.CandidateOutcome{Epoch: 1, Revision: 1, Outcome: loopruntimev1.CandidateFailed}
	held.Status.CandidateOutcome = &want
	if err := admin.Status().Patch(ctx, held, patch, client.FieldOwner("loop-runtime-delivery-agent")); err != nil {
		t.Fatal(err)
	}
	h := read(t, key)
	if err := releaseapply.RecordStatus(ctx, admin, h, releaseapply.Admit(h).Status); err != nil {
		t.Fatalf("the operator's status write: %v", err)
	}
	got := read(t, key)
	if got.Status.CandidateOutcome == nil || *got.Status.CandidateOutcome != want {
		t.Fatalf("outcome %+v after the operator's write, want %+v", got.Status.CandidateOutcome, want)
	}
	for _, m := range got.ManagedFields {
		if m.Manager == releaseapply.FieldManagerStatus && m.FieldsV1 != nil && strings.Contains(string(m.FieldsV1.Raw), "candidateOutcome") {
			t.Fatalf("the operator's field manager manages candidateOutcome: %s", m.FieldsV1.Raw)
		}
	}
}

// ReleaseChanged lets through what the API server's updates above may not show alone: another
// object of the release's name (an informer may deliver a deletion and a creation as one
// update), and the mark of deletion with no change of the generation.
func TestReleaseChangedTakesAReplacementAndAMarkOfDeletion(t *testing.T) {
	filter := releaseapply.ReleaseChanged()
	old := &loopruntimev1.EnvironmentRelease{ObjectMeta: metav1.ObjectMeta{
		Namespace: "n", Name: "environment", UID: types.UID("11111111-0000-0000-0000-000000000001"), Generation: 1,
		Finalizers: []string{loopruntimev1.EnvironmentReleaseFinalizer},
	}}
	replaced := old.DeepCopy()
	replaced.UID = "11111111-0000-0000-0000-000000000002"
	deleting := old.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	same := old.DeepCopy()
	same.ResourceVersion = "2"
	for _, tc := range []struct {
		name     string
		old, new client.Object
		want     bool
	}{
		{"another object of the name", old, replaced, true},
		{"the mark of deletion alone", old, deleting, true},
		{"nothing but the resourceVersion", old, same, false},
		{"no old object", nil, old, true},
	} {
		if got := filter.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
			t.Errorf("ReleaseChanged of %s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Each step the reconciler takes tells the controller what comes next, since the watch no
// longer delivers the operator's own status writes: the intent's write requeues the release,
// the effects' result and error are the reconciler's, a recorded refusal and a recorded
// deletion end the passes, and the refusal of a newer status schema is retried.
func TestEachStepTellsWhatComesNext(t *testing.T) {
	ctx := context.Background()
	pass := func(t *testing.T, rec *releaseapply.Reconciler, key types.NamespacedName) (reconcile.Result, error) {
		t.Helper()
		return rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	}
	t.Run("the intent's write requeues the release", func(t *testing.T) {
		r := newRelease(t, 1, 1, "snapshot-1")
		key := client.ObjectKeyFromObject(r)
		effects := &recorder{}
		rec := reconciler(t, admin, admin, effects)
		if _, err := pass(t, rec, key); err != nil {
			t.Fatal(err)
		}
		res, err := pass(t, rec, key)
		if err != nil || res.RequeueAfter != releaseapply.NextStep || read(t, key).Status.Intent == nil || effects.count() != 0 {
			t.Fatalf("the intent's step: %+v, %v, intent %+v, %d effects; want a requeue after %s, the intent and no effect",
				res, err, read(t, key).Status.Intent, effects.count(), releaseapply.NextStep)
		}
	})
	t.Run("the effects' result and error are the reconciler's", func(t *testing.T) {
		r := newRelease(t, 1, 1, "snapshot-1")
		key := client.ObjectKeyFromObject(r)
		failed := errors.New("an effect failed")
		effects := &answering{result: reconcile.Result{RequeueAfter: 7 * time.Second}}
		rec := reconciler(t, admin, admin, effects)
		for range 2 {
			if _, err := pass(t, rec, key); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := pass(t, rec, key); err != nil || res != effects.result {
			t.Fatalf("the effects' step: %+v, %v; want %+v", res, err, effects.result)
		}
		effects.result, effects.err = reconcile.Result{}, failed
		if _, err := pass(t, rec, key); !errors.Is(err, failed) {
			t.Fatalf("the effects' step: %v; want the effects' error", err)
		}
	})
	t.Run("a recorded refusal ends the passes", func(t *testing.T) {
		r := newRelease(t, 1, 2, "snapshot-2")
		key := client.ObjectKeyFromObject(r)
		rec := reconciler(t, admin, admin, &recorder{})
		for range 2 {
			if _, err := pass(t, rec, key); err != nil {
				t.Fatal(err)
			}
		}
		held := read(t, key)
		patch := client.MergeFrom(held.DeepCopy())
		held.Spec.Revision, held.Spec.Snapshot = 1, []byte("snapshot-1")
		if err := admin.Patch(ctx, held, patch); err != nil {
			t.Fatal(err)
		}
		if _, err := pass(t, rec, key); err != nil {
			t.Fatalf("the refusal's step: %v", err)
		}
		if res, err := pass(t, rec, key); err != nil || res != (reconcile.Result{}) {
			t.Fatalf("the pass after a recorded refusal: %+v, %v; want none queued", res, err)
		}
	})
	t.Run("a recorded deletion ends the passes", func(t *testing.T) {
		r := newRelease(t, 1, 1, "snapshot-1")
		key := client.ObjectKeyFromObject(r)
		rec := reconciler(t, admin, admin, &recorder{})
		if _, err := pass(t, rec, key); err != nil {
			t.Fatal(err)
		}
		if err := admin.Delete(ctx, read(t, key)); err != nil {
			t.Fatal(err)
		}
		if _, err := pass(t, rec, key); err != nil {
			t.Fatalf("the deletion's step: %v", err)
		}
		if res, err := pass(t, rec, key); err != nil || res != (reconcile.Result{}) {
			t.Fatalf("the pass after a recorded deletion: %+v, %v; want none queued", res, err)
		}
	})
	t.Run("a newer status schema is retried", func(t *testing.T) {
		r := newRelease(t, 1, 1, "snapshot-1")
		key := client.ObjectKeyFromObject(r)
		held := read(t, key)
		held.Status.SchemaVersion = loopruntimev1.EnvironmentReleaseStatusSchemaVersion + 1
		if err := admin.Status().Update(ctx, held); err != nil {
			t.Fatal(err)
		}
		_, err := pass(t, reconciler(t, admin, admin, &recorder{}), key)
		if !errors.Is(err, releaseapply.ErrNewerStatusSchema) || errors.Is(err, reconcile.TerminalError(nil)) {
			t.Fatalf("the refusal of a newer status schema: %v; want ErrNewerStatusSchema, not terminal", err)
		}
	})
}

// answering is effects that answer what the test sets.
type answering struct {
	result reconcile.Result
	err    error
}

func (e *answering) Apply(context.Context, *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	return e.result, e.err
}
