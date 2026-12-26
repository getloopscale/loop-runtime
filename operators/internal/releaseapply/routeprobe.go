// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// RouteProbe tells whether the routers of the cell serve a route from the instance it leads
// to: nil once they do, an error that wraps routes.ErrNotConverged while they do not.
// routes.Prober is the cell's.
type RouteProbe interface {
	Serves(ctx context.Context, route routes.Served) error
}

// Reasons of the RouteConverged condition.
const (
	// ReasonRouteConverged: every router serves the confirmed revision's routes from the
	// instances they lead to.
	ReasonRouteConverged = "RouteConverged"
	// ReasonRouteConverging: a router does not serve them yet, and the deadline has not run
	// out. Nothing is retired.
	ReasonRouteConverging = "RouteConverging"
	// ReasonRouteNotConverged: a router still does not serve them past the deadline. Nothing
	// is retired; the probe goes on.
	ReasonRouteNotConverged = "RouteNotConverged"
	// ReasonRouteNotProvable: a route of the revision is one the probe cannot tell about (a
	// route to the KEDA interceptor, #1711, or a rule other than hosts). Nothing is retired.
	ReasonRouteNotProvable = "RouteNotProvable"
)

// DefaultRouteDeadline is how long the routers may take to serve a confirmed revision's routes
// before the release says RouteNotConverged, when Applier.RouteDeadline is zero. It only
// changes what the status says: nothing is retired before they do, however long it takes.
const DefaultRouteDeadline = 2 * time.Minute

// routeRetry is how long the operator waits before it asks the routers again.
const routeRetry = 5 * time.Second

// ErrRouteNotProvable: a route of the revision is one the probe cannot tell about.
var ErrRouteNotProvable = errors.New("the probe cannot tell which instance the route serves")

// retire takes the next step of the retirement of the roots no revision uses once the
// confirmed revision's objects are applied (§6.2), proving the routes of those objects.
func (a *Applier) retire(ctx context.Context, release *loopruntimev1.EnvironmentRelease, snap celldelivery.Snapshot,
	objects []celldelivery.SnapshotObject, p celldelivery.Placement) (reconcile.Result, error) {
	rec, err := a.Roots.Get(ctx, Environment(release))
	if err != nil {
		return reconcile.Result{}, err
	}
	if rec.Candidate != 0 || rec.Confirmed != release.Spec.Revision {
		return reconcile.Result{}, nil
	}
	served, err := servedRoutes(release.Namespace, snap, objects, p, rec)
	return a.retireUnused(ctx, release, rec, served, err)
}

// retireUnused takes the next step of the retirement of the roots no revision uses, on the
// record rec read with no candidate: decide one, or move one decided towards Gone. served are
// the routes the routers must serve from the confirmed revision's instances, as servedRoutes
// gives them (and its error, which says the probe cannot tell). A root is decided for
// retirement only once every router serves them (routes.Prober), so an instance the confirmed
// revision replaced keeps running while a router may still send it a request. This is how the
// operator meets GDrainInstalled of formal/delivery/ApplyDesign.tla for its roots, which
// roots.Store.Drained does not look into (it reads only roots that are core Services).
//
// The pass of the confirmed revision calls it (retire), and so does the step that abandons a
// candidate, whose roots no revision uses from then on: a stalled generation applies nothing
// more, so its pass never reaches retire.
func (a *Applier) retireUnused(ctx context.Context, release *loopruntimev1.EnvironmentRelease, rec roots.Record,
	served []routes.Served, servedErr error) (reconcile.Result, error) {
	env := Environment(release)
	if rec.Candidate != 0 {
		return reconcile.Result{}, fmt.Errorf("releaseapply: no root is retired while revision %d is being prepared", rec.Candidate)
	}
	protected := rec.Protected()
	var unused, ending []string
	for name, root := range rec.Roots {
		switch root.State {
		case roots.StatePreparing, roots.StateRetained:
			if !protected[name] {
				unused = append(unused, name)
			}
		case roots.StateRetiring, roots.StateTerminating:
			ending = append(ending, name)
		}
	}
	sort.Strings(unused)
	sort.Strings(ending)
	if len(unused) > 0 {
		if converged, res, err := a.routesConverged(ctx, release, served, servedErr); !converged || err != nil {
			return res, err
		}
		plan, err := a.Roots.PlanRetire(ctx, env, a.Generation, unused[0])
		switch {
		case errors.Is(err, roots.ErrNotRetirable):
			// A write to the root or its namespace is pending, or a revision is being
			// prepared: the next read decides again.
			return reconcile.Result{RequeueAfter: pendingRetry}, nil
		case err != nil:
			return reconcile.Result{}, fmt.Errorf("decide the retirement of root %s: %w", unused[0], err)
		}
		if err := a.Roots.CommitRetire(ctx, plan); errors.Is(err, roots.ErrStaleDecision) {
			return reconcile.Result{RequeueAfter: nextStep}, nil
		} else if err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{RequeueAfter: nextStep}, nil
	}
	if len(ending) == 0 {
		return reconcile.Result{}, nil
	}
	if a.Dependents == nil {
		return reconcile.Result{}, errors.New("releaseapply: Dependents is required to delete the roots being retired")
	}
	del := &roots.Deleter{Store: a.Roots, Dynamic: a.Dynamic, Dependents: a.Dependents}
	st, err := del.Delete(ctx, env, ending[0])
	switch {
	case errors.Is(err, roots.ErrChanged), errors.Is(err, roots.ErrStaleDecision):
		return reconcile.Result{RequeueAfter: nextStep}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("delete root %s: %w", ending[0], err)
	case st == roots.StateTerminating:
		// The garbage collector deletes its dependents first.
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	return reconcile.Result{RequeueAfter: nextStep}, nil
}

// routesConverged reports whether every router serves the confirmed revision's routes from the
// instances they lead to, and records it on the release's RouteConverged condition.
func (a *Applier) routesConverged(ctx context.Context, release *loopruntimev1.EnvironmentRelease, served []routes.Served, err error) (bool, reconcile.Result, error) {
	if errors.Is(err, ErrRouteNotProvable) {
		// Nothing a later read would tell differently: the revision's routes stay as they are.
		return false, reconcile.Result{}, a.routeCondition(ctx, release, metav1.ConditionFalse, ReasonRouteNotProvable, err.Error())
	}
	if err != nil {
		return false, reconcile.Result{}, err
	}
	for _, route := range served {
		if a.Routes == nil {
			err = fmt.Errorf("%w: the operator has no route probe", routes.ErrNotConverged)
		} else {
			err = a.Routes.Serves(ctx, route)
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, routes.ErrNotConverged) {
			return false, reconcile.Result{}, fmt.Errorf("probe the routes of revision %d: %w", release.Spec.Revision, err)
		}
		reason := ReasonRouteConverging
		if c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeRouteConverged); c != nil &&
			c.ObservedGeneration == release.Generation && c.Status == metav1.ConditionFalse &&
			a.now().Sub(c.LastTransitionTime.Time) >= a.routeDeadline() {
			reason = ReasonRouteNotConverged
		}
		if err := a.routeCondition(ctx, release, metav1.ConditionFalse, reason, err.Error()); err != nil {
			return false, reconcile.Result{}, err
		}
		return false, reconcile.Result{RequeueAfter: routeRetry}, nil
	}
	if err := a.routeCondition(ctx, release, metav1.ConditionTrue, ReasonRouteConverged,
		fmt.Sprintf("every router serves the routes of revision %d from the instances they lead to", release.Spec.Revision)); err != nil {
		return false, reconcile.Result{}, err
	}
	return true, reconcile.Result{}, nil
}

// routeCondition records the RouteConverged condition of the release's generation. A
// condition of an earlier generation is dropped first, so its time never counts against the
// deadline of this one; one of this generation keeps the time its status last changed.
func (a *Applier) routeCondition(ctx context.Context, release *loopruntimev1.EnvironmentRelease, status metav1.ConditionStatus, reason, message string) error {
	st := *release.Status.DeepCopy()
	if c := meta.FindStatusCondition(st.Conditions, loopruntimev1.TypeRouteConverged); c != nil && c.ObservedGeneration != release.Generation {
		meta.RemoveStatusCondition(&st.Conditions, loopruntimev1.TypeRouteConverged)
	}
	changed := meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: loopruntimev1.TypeRouteConverged, Status: status, Reason: reason,
		Message: truncate(message, loopruntimev1.MaxStatusMessageLength), ObservedGeneration: release.Generation,
		LastTransitionTime: metav1.NewTime(a.now()),
	})
	if !changed {
		return nil
	}
	return a.RecordStatus(ctx, release, st)
}

func (a *Applier) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Applier) routeDeadline() time.Duration {
	if a.RouteDeadline > 0 {
		return a.RouteDeadline
	}
	return DefaultRouteDeadline
}

// hostRule is a route rule of hosts alone, as the renderer writes it.
var hostRule = regexp.MustCompile("^Host\\(`([^`]+)`\\)( \\|\\| Host\\(`([^`]+)`\\))*$")
var hostOf = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// servedRoutes are the routes of the confirmed revision's objects that lead to a workload
// instance: the hosts of every stable route (the routes and domain units; a canary's weighted
// routes are its promotion's) by the workload they lead to, with the revision of the instance
// serving it. A route to anything else of the snapshot, or with a rule the probe cannot ask,
// is ErrRouteNotProvable.
func servedRoutes(namespace string, snap celldelivery.Snapshot, objects []celldelivery.SnapshotObject, p celldelivery.Placement, rec roots.Record) ([]routes.Served, error) {
	units := map[string]loopruntimev1.OwnershipUnit{}
	for _, r := range snap.Roots {
		units[r.Name] = r.Unit
	}
	// The Service name a route reaches each workload's instance by, and the names of the
	// revision Middlewares of each workload's instances (celldelivery.Rewrite).
	workloadOf := map[string]string{}
	revisionOf := map[string]map[string]bool{}
	for _, o := range objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if units[o.Root] != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		switch {
		case u.GetKind() == "Service" && u.GetAPIVersion() == "v1":
			workloadOf[u.GetName()] = o.Root
		case u.GetKind() == "Middleware":
			if revisionOf[o.Root] == nil {
				revisionOf[o.Root] = map[string]bool{}
			}
			revisionOf[o.Root][u.GetName()] = true
		}
	}
	hosts := map[string][]string{}
	for _, o := range objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if u.GetKind() != "IngressRoute" || (units[o.Root] != loopruntimev1.OwnershipUnitRoutes && units[o.Root] != loopruntimev1.OwnershipUnitDomain) {
			continue
		}
		list, _, _ := unstructured.NestedSlice(o.Manifest, "spec", "routes")
		for i, r := range list {
			route, _ := r.(map[string]any)
			match, _ := route["match"].(string)
			if !hostRule.MatchString(match) {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d matches %q, not hosts alone", ErrRouteNotProvable, u.GetName(), i, match)
			}
			services, _, _ := unstructured.NestedSlice(route, "services")
			if len(services) != 1 {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d leads to %d services", ErrRouteNotProvable, u.GetName(), i, len(services))
			}
			svc, _ := services[0].(map[string]any)
			name, _ := svc["name"].(string)
			kind, _ := svc["kind"].(string)
			workload, ok := workloadOf[name]
			if !ok || (kind != "" && kind != "Service") {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d leads to %s %q, not a workload instance", ErrRouteNotProvable, u.GetName(), i, kind, name)
			}
			// The answer names its instance only through the workload's revision Middleware,
			// the last of the route: a route without it never would, however long the probe
			// asks.
			middlewares, _, _ := unstructured.NestedSlice(route, "middlewares")
			last := ""
			if len(middlewares) > 0 {
				ref, _ := middlewares[len(middlewares)-1].(map[string]any)
				last, _ = ref["name"].(string)
			}
			if !revisionOf[workload][last] {
				return nil, fmt.Errorf("%w: IngressRoute %s route %d does not end with the revision Middleware of workload %s", ErrRouteNotProvable, u.GetName(), i, workload)
			}
			for _, m := range hostOf.FindAllStringSubmatch(match, -1) {
				hosts[workload] = append(hosts[workload], m[1])
			}
		}
	}
	workloads := make([]string, 0, len(hosts))
	for w := range hosts {
		workloads = append(workloads, w)
	}
	sort.Strings(workloads)
	out := make([]routes.Served, 0, len(workloads))
	for _, w := range workloads {
		serving := p.Serving[w]
		revision := rec.Roots[serving].Revision
		if revision <= 0 {
			return nil, fmt.Errorf("releaseapply: workload %s is served by root %s, whose revision is not on record", w, serving)
		}
		hs := slices.Clone(hosts[w])
		slices.Sort(hs)
		out = append(out, routes.Served{Namespace: namespace, Hosts: slices.Compact(hs), Revision: revision})
	}
	return out, nil
}
