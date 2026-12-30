// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// heldRoutes is a RouteProbe whose routers serve the revision the test says, and that keeps
// every route it was asked about.
type heldRoutes struct {
	mu     sync.Mutex
	serves int64
	asked  []routes.Served
}

func (h *heldRoutes) serve(revision int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.serves = revision
}

func (h *heldRoutes) Serves(_ context.Context, route routes.Served) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, route)
	if h.serves != route.Revision {
		return fmt.Errorf("%w: the routers serve revision %d, want %d", routes.ErrNotConverged, h.serves, route.Revision)
	}
	return nil
}

func (h *heldRoutes) questions() []routes.Served {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked)
}

// The instance a confirmed revision replaced keeps running until the routers serve the route
// from the new one: a pass of the confirmed revision whose probe still sees the old instance
// retires nothing, and the first pass after the routers serve the new instance retires it.
func TestTheReplacedInstanceIsRetiredOnlyOnceTheRouteServesTheNewOne(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, imageA) }})
	probe := &heldRoutes{serves: 1}
	f.applier.RouteConvergence = probe
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass of revision 1: %v", err)
	}
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	f.deliver(t, 2, servedSnapshot(t, f.release.Namespace, imageB))
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass that prepares revision 2: %v", err)
	}
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}

	// The routers still serve revision 1: the pass moves the route to revision 2's instance
	// and retires nothing.
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass of the confirmed revision 2, routers on revision 1: %v", err)
	}
	if got := stableBackend(t, f.release.Namespace); got != deploymentsByRoot(t, f.release.Namespace)["web-workload-r2"].Name {
		t.Fatalf("the stable route leads to Service %s once revision 2 is confirmed, want revision 2's instance", got)
	}
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s while the routers serve it, want Retained", st)
	}
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)

	// The routers serve revision 2: the next pass retires revision 1's instance.
	probe.serve(2)
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass of the confirmed revision 2, routers on revision 2: %v", err)
	}
	if st := f.rootRecord(t, "web-workload-r1").State; st == roots.StateRetained || st == roots.StatePreparing {
		t.Fatalf("revision 1's workload root is %s once the routers serve revision 2, want it retired", st)
	}
	routeConverged(t, read(t, key), metav1.ConditionTrue, releaseapply.ReasonRouteConverged)
	for _, root := range []string{"web-r1", "web-routes-r1", "web-workload-r2"} {
		if st := f.rootRecord(t, root).State; st != roots.StateRetained {
			t.Fatalf("root %s of the confirmed revision is %s, want Retained", root, st)
		}
	}
	want := routes.Served{Namespace: f.release.Namespace, Hosts: []string{"web.apps.example.com"}, Revision: 2}
	asked := probe.questions()
	if len(asked) == 0 {
		t.Fatal("the probe was never asked about the route")
	}
	for _, q := range asked {
		if q.Namespace != want.Namespace || !slices.Equal(q.Hosts, want.Hosts) || q.Revision != want.Revision {
			t.Fatalf("the probe was asked about %+v, want %+v", q, want)
		}
	}
}

// routeConverged fails unless the release's RouteConverged condition, of its generation, has
// the status and reason given.
func routeConverged(t *testing.T, r *loopruntimev1.EnvironmentRelease, status metav1.ConditionStatus, reason string) {
	t.Helper()
	for _, c := range r.Status.Conditions {
		if c.Type == loopruntimev1.TypeRouteConverged {
			if c.Status != status || c.Reason != reason || c.ObservedGeneration != r.Generation {
				t.Fatalf("RouteConverged is %s %s for generation %d (%s), want %s %s for generation %d", c.Status, c.Reason, c.ObservedGeneration, c.Message, status, reason, r.Generation)
			}
			return
		}
	}
	t.Fatalf("the release has no RouteConverged condition, want %s %s: %+v", status, reason, r.Status.Conditions)
}

// confirmedTwice delivers revision 1 and revision 2 with another image, each applied and
// confirmed, and returns the release's key: the pass after it is the first of the confirmed
// revision 2.
func confirmedTwice(t *testing.T, f *effectsFixture, snapshot func(ns, digest string) []byte) types.NamespacedName {
	t.Helper()
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	for rev, digest := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		revision := int64(rev + 1)
		if revision > 1 {
			f.deliver(t, revision, snapshot(f.release.Namespace, digest))
		}
		if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
			t.Fatalf("the pass that prepares revision %d: %v", revision, err)
		}
		if r := read(t, key); stalled(r) {
			t.Fatalf("revision %d stalled: %+v", revision, r.Status.Conditions)
		}
		if err := f.roots.Confirm(ctx, env, f.applier.Generation, revision); err != nil {
			t.Fatalf("confirm revision %d: %v", revision, err)
		}
	}
	return key
}

// The deadline only changes what the release says: past it, a route the routers still do not
// serve from the new instance is RouteNotConverged, the replaced instance keeps running, and the
// probe goes on until the routers serve it.
func TestARouteThatDoesNotConvergeInTimeKeepsTheReplacedInstance(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, strings.Repeat("a", 64)) }})
	probe := &heldRoutes{serves: 1}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	f.applier.RouteConvergence, f.applier.RouteDeadline, f.applier.Now = probe, time.Minute, func() time.Time { return now }
	key := confirmedTwice(t, f, func(ns, digest string) []byte { return servedSnapshot(t, ns, digest) })
	ctx := context.Background()
	pass := func(what string) {
		t.Helper()
		if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	pass("the first pass of the confirmed revision 2")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
	now = now.Add(59 * time.Second)
	pass("a pass before the deadline")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
	now = now.Add(time.Second)
	pass("the pass at the deadline")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteNotConverged)
	now = now.Add(time.Hour)
	pass("a pass an hour later")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteNotConverged)
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s while the routers still serve it past the deadline, want Retained", st)
	}
	probe.serve(2)
	pass("the pass once the routers serve revision 2")
	routeConverged(t, read(t, key), metav1.ConditionTrue, releaseapply.ReasonRouteConverged)
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetiring {
		t.Fatalf("revision 1's workload root is %s once the routers serve revision 2, want Retiring", st)
	}
	pass("the pass after the decision")
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateTerminating && st != roots.StateGone {
		t.Fatalf("revision 1's workload root is %s after the pass that deletes it, want Terminating or Gone", st)
	}
}

// Without a probe nothing is proven, so nothing is retired.
func TestNoProbeRetiresNothing(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, strings.Repeat("a", 64)) }})
	key := confirmedTwice(t, f, func(ns, digest string) []byte { return servedSnapshot(t, ns, digest) })
	if _, err := f.applier.Apply(context.Background(), f.admitted(t, key)); err != nil {
		t.Fatalf("the pass of the confirmed revision 2: %v", err)
	}
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
	if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s with no probe, want Retained", st)
	}
}

// A route the probe cannot ask about (a rule of more than hosts) is RouteNotProvable, and the
// replaced instance stays, however the routers answer.
func TestARouteThatCannotBeProbedRetiresNothing(t *testing.T) {
	for what, snapshot := range map[string]func(ns, digest string) []byte{
		"a rule other than hosts": func(ns, digest string) []byte {
			snap, err := celldelivery.ParseSnapshot(servedSnapshot(t, ns, digest))
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range snap.Objects {
				if o.Manifest["kind"] == "IngressRoute" {
					r := o.Manifest["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
					r["match"] = r["match"].(string) + " && PathPrefix(`/api`)"
				}
			}
			b, err := celldelivery.EncodeSnapshot(snap)
			if err != nil {
				t.Fatal(err)
			}
			return b
		},
		// A snapshot of an API that rendered no revision Middleware: no answer would ever
		// name its instance.
		"a route without the revision Middleware": func(ns, digest string) []byte { return imageSnapshot(t, ns, digest) },
	} {
		t.Run(what, func(t *testing.T) {
			f := effectsFor(t, faults{snapshot: func(ns string) []byte { return snapshot(ns, strings.Repeat("a", 64)) }})
			probe := &heldRoutes{serves: 2}
			f.applier.RouteConvergence = probe
			key := confirmedTwice(t, f, snapshot)
			if _, err := f.applier.Apply(context.Background(), f.admitted(t, key)); err != nil {
				t.Fatalf("the pass of the confirmed revision 2: %v", err)
			}
			routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteNotProvable)
			if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateRetained {
				t.Fatalf("revision 1's workload root is %s on a route the probe cannot ask, want Retained", st)
			}
			if len(probe.questions()) != 0 {
				t.Fatalf("the probe was asked %v about a route it cannot tell", probe.questions())
			}
		})
	}
}

// The deadline of a revision counts from its own first probe: a revision confirmed after one
// whose routes ran past the deadline starts RouteConverging again.
func TestADeadlineOfAnEarlierRevisionDoesNotCount(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, strings.Repeat("a", 64)) }})
	probe := &heldRoutes{serves: 1}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	f.applier.RouteConvergence, f.applier.RouteDeadline, f.applier.Now = probe, time.Minute, func() time.Time { return now }
	key := confirmedTwice(t, f, func(ns, digest string) []byte { return servedSnapshot(t, ns, digest) })
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	pass := func(what string) {
		t.Helper()
		if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	pass("the first pass of the confirmed revision 2")
	now = now.Add(2 * time.Minute)
	pass("a pass of revision 2 past the deadline")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteNotConverged)
	f.deliver(t, 3, servedSnapshot(t, f.release.Namespace, strings.Repeat("c", 64)))
	pass("the pass that prepares revision 3")
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 3); err != nil {
		t.Fatalf("confirm revision 3: %v", err)
	}
	pass("the first pass of the confirmed revision 3")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
	// The condition the first pass wrote keeps the time revision 2's went False, if it was
	// not dropped: the next pass would then find the deadline run out at once.
	pass("a second pass of revision 3 within its deadline")
	routeConverged(t, read(t, key), metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
}

// Nothing of the confirmed revision is retired while the next one is a candidate, however
// well the routers already serve it: the retirement waits for the core to activate the
// candidate (its outcome, then Settle's Confirm), and the stable route moves only on the pass
// after it (StableRouteServesActivated of formal/delivery/ApplyDesign.tla, #1715).
func TestNothingIsRetiredBeforeTheCoreActivatesTheCandidate(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, imageA) }})
	// A probe that says yes to any revision: only the activation can hold the retirement.
	probe := &heldRoutes{serves: 2}
	f.applier.RouteConvergence = probe
	f.applyRead(t)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	if !f.settle(t) {
		t.Fatal("settle did not confirm revision 1 on its outcome")
	}
	f.applyRead(t)
	first := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"].Name

	f.deliver(t, 2, servedSnapshot(t, f.release.Namespace, imageB))
	for pass := 1; pass <= 2; pass++ {
		f.applyRead(t)
		f.settle(t)
		if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
			t.Fatalf("pass %d: record confirmed %d candidate %d before the outcome of revision 2, want 1 and 2", pass, rec.Confirmed, rec.Candidate)
		}
		if got := stableBackend(t, f.release.Namespace); got != first {
			t.Fatalf("pass %d: the stable route leads to %s while revision 2 is not activated, want revision 1's %s", pass, got, first)
		}
		for _, root := range []string{"web-workload-r1", "web-routes-r1"} {
			if st := f.rootRecord(t, root).State; st != roots.StateRetained {
				t.Fatalf("pass %d: root %s of the active revision is %s while revision 2 is not activated, want Retained", pass, root, st)
			}
		}
	}
	if asked := probe.questions(); len(asked) != 0 {
		t.Fatalf("the routers were asked about %+v before revision 2 was activated, want no question", asked)
	}

	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	if !f.settle(t) {
		t.Fatal("settle did not confirm revision 2 on its outcome")
	}
	f.applyRead(t)
	if got, want := stableBackend(t, f.release.Namespace), deploymentsByRoot(t, f.release.Namespace)["web-workload-r2"].Name; got != want {
		t.Fatalf("the stable route leads to %s once revision 2 is activated, want its instance %s", got, want)
	}
	// Each pass takes at most one step of the retirement of revision 1's workload root.
	for pass := 1; ; pass++ {
		st := f.rootRecord(t, "web-workload-r1").State
		if st != roots.StateRetained && st != roots.StatePreparing {
			break
		}
		if pass > 4 {
			t.Fatalf("revision 1's workload root is still %s after %d passes of the activated revision 2, want it retired", st, pass)
		}
		f.applyRead(t)
	}
}

// A component with no confirmed instance is served by the candidate's own instance before
// the core activates it: on a first deploy the stable route leads to the candidate's
// Service, so certifying its route (B27) can ask the routers at all. Its traffic reaches
// only pods that passed their readiness: the Service selects the candidate's pods and does
// not publish the addresses of the ones that are not ready (FirstRoute.tla).
func TestTheFirstCandidateIsServedOnlyThroughTheEndpointsOfItsReadyPods(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, strings.Repeat("a", 64)) }})
	f.applier.RouteConvergence = &heldRoutes{serves: 1}
	f.applyRead(t)
	if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 1 {
		t.Fatalf("record confirmed %d candidate %d, want revision 1 the candidate of a first deploy", rec.Confirmed, rec.Candidate)
	}
	candidate := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"]
	backend := stableBackend(t, f.release.Namespace)
	svc := &corev1.Service{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: backend}, svc); err != nil {
		t.Fatalf("read the Service %s the stable route leads to: %v", backend, err)
	}
	if svc.Spec.PublishNotReadyAddresses {
		t.Fatalf("the Service %s of the first candidate publishes the addresses of pods that are not ready", backend)
	}
	if len(svc.Spec.Selector) == 0 {
		t.Fatalf("the Service %s selects no pod: its endpoints would not follow the readiness of any", backend)
	}
	for k, v := range svc.Spec.Selector {
		if candidate.Spec.Template.Labels[k] != v {
			t.Fatalf("the Service %s selects %s=%s, which the pods of the candidate %s do not carry (%v)", backend, k, v, candidate.Name, candidate.Spec.Template.Labels)
		}
	}
}

// A pass of the confirmed revision whose certification writes the status, as when a
// component's health moves, records its route condition on the release the certification
// left: on the read before it, the route condition's apply would conflict with the status
// the certification wrote, and the pass would end on an error instead of the condition.
func TestTheRouteConditionFollowsTheCertificationOfTheSamePass(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, imageA) }})
	f.applier.RouteConvergence = &heldRoutes{serves: 1}
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass of revision 1: %v", err)
	}
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	f.deliver(t, 2, servedSnapshot(t, f.release.Namespace, imageB))
	if _, err := f.applier.Apply(ctx, f.admitted(t, key)); err != nil {
		t.Fatalf("the pass that prepares revision 2: %v", err)
	}
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	release := f.admitted(t, key)
	// The health the last certification recorded is gone: this pass's certification writes it
	// again before the retirement decides anything.
	patch := client.MergeFrom(release.DeepCopy())
	release.Status.Components = nil
	if err := admin.Status().Patch(ctx, release, patch); err != nil {
		t.Fatalf("clear the components of the status: %v", err)
	}
	if _, err := f.applier.Apply(ctx, read(t, key)); err != nil {
		t.Fatalf("the pass of the confirmed revision 2 whose certification writes the status: %v", err)
	}
	after := read(t, key)
	if len(after.Status.Components) == 0 {
		t.Fatal("the pass did not certify the components again")
	}
	routeConverged(t, after, metav1.ConditionFalse, releaseapply.ReasonRouteConverging)
}
