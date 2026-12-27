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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// retireConfirmed takes the next step of the retirement of the roots no revision uses, with
// the routes of the confirmed revision read from its copy (snapshotCopy): the step of
// a release whose own revision ended, once Settle gave its candidate up. A record with a
// candidate, or with no confirmed revision, retires nothing.
func (a *Applier) retireConfirmed(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	env, ns := Environment(release), release.Namespace
	rec, ok, err := a.Roots.Lookup(ctx, env)
	if err != nil || !ok || rec.Candidate != 0 || rec.Confirmed == 0 {
		return reconcile.Result{}, err
	}
	raw, err := a.snapshotCopy(ctx, ns, env, rec.Confirmed)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("read the copy of the confirmed revision %d: %w", rec.Confirmed, err)
	}
	snap, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("the copy of the confirmed revision %d: %w", rec.Confirmed, err)
	}
	p, err := a.placement(ctx, env, ns, snap, rec.Snapshots[rec.Confirmed])
	if err != nil {
		return reconcile.Result{}, err
	}
	objects, err := celldelivery.Rewrite(snap, p)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("the copy of the confirmed revision %d: %w", rec.Confirmed, err)
	}
	served, err := servedRoutes(ns, snap, objects, p, rec)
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
// A root that leads routes to instances (a routes, domain or canary root) is retired first,
// with no probe: while its IngressRoute is there, a router that holds it and the confirmed
// revision's, with the same host and priority, may keep serving it, so the probe would never
// see the confirmed instances served (DeleteStaleRoute with GStaleRouteFirst of
// formal/delivery/ApplyDesign.tla). Traefik installs each provider snapshot whole, so a
// router goes from that IngressRoute to the confirmed one and never to none
// (TestARouteSwapUnderTrafficLeavesNoRouterWithoutTheHost in kindtest). The probe holds the
// retirement of the other roots only.
//
// The pass of the confirmed revision calls it (retire), and so does the step of a release
// whose revision ended once its candidate was given up (retireConfirmed).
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
	decide, err := a.routingFirst(ctx, release.Namespace, unused)
	if err != nil {
		return reconcile.Result{}, err
	}
	end, err := a.routingFirst(ctx, release.Namespace, ending)
	if err != nil {
		return reconcile.Result{}, err
	}
	switch {
	case len(decide) > 0 && decide[0].routing:
		return a.decideRetirement(ctx, env, decide[0].name)
	case len(end) > 0 && end[0].routing:
		// Its IngressRoutes go before any instance is decided: until they do, a router may
		// still serve them.
		return a.deleteStep(ctx, env, end[0].name)
	case len(decide) > 0:
		if converged, res, err := a.routesConverged(ctx, release, served, servedErr); !converged || err != nil {
			return res, err
		}
		return a.decideRetirement(ctx, env, decide[0].name)
	case len(end) > 0:
		return a.deleteStep(ctx, env, end[0].name)
	}
	return reconcile.Result{}, nil
}

// decideRetirement decides to retire one root, on a read of the record.
func (a *Applier) decideRetirement(ctx context.Context, env, name string) (reconcile.Result, error) {
	plan, err := a.Roots.PlanRetire(ctx, env, a.Generation, name)
	switch {
	case errors.Is(err, roots.ErrNotRetirable):
		// A write to the root or its namespace is pending, a revision is being prepared, or
		// the confirmed revision has not written every root it reuses yet: the next read
		// decides again.
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("decide the retirement of root %s: %w", name, err)
	}
	if err := a.Roots.CommitRetire(ctx, plan); errors.Is(err, roots.ErrStaleDecision) {
		return reconcile.Result{RequeueAfter: nextStep}, nil
	} else if err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: nextStep}, nil
}

// deleteStep moves one root being retired towards Gone.
func (a *Applier) deleteStep(ctx context.Context, env, name string) (reconcile.Result, error) {
	if a.Dependents == nil {
		return reconcile.Result{}, errors.New("releaseapply: Dependents is required to delete the roots being retired")
	}
	del := &roots.Deleter{Store: a.Roots, Dynamic: a.Dynamic, Dependents: a.Dependents}
	st, err := del.Delete(ctx, env, name)
	switch {
	case errors.Is(err, roots.ErrChanged), errors.Is(err, roots.ErrStaleDecision):
		return reconcile.Result{RequeueAfter: nextStep}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("delete root %s: %w", name, err)
	case st == roots.StateTerminating:
		// The garbage collector deletes its dependents first.
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	return reconcile.Result{RequeueAfter: nextStep}, nil
}

// pendingRoot is a root no revision uses, and whether it leads routes to instances.
type pendingRoot struct {
	name    string
	routing bool
}

// routingUnits are the units whose roots hold IngressRoutes that lead to workload instances.
var routingUnits = map[loopruntimev1.OwnershipUnit]bool{
	loopruntimev1.OwnershipUnitRoutes: true, loopruntimev1.OwnershipUnitDomain: true, loopruntimev1.OwnershipUnitCanary: true,
}

// routingFirst orders roots no revision uses: those that lead routes first, then the others, each by
// name. A root's unit is read from its OwnershipRoot; one that is gone leads nothing.
func (a *Applier) routingFirst(ctx context.Context, namespace string, names []string) ([]pendingRoot, error) {
	out := make([]pendingRoot, 0, len(names))
	for _, name := range names {
		root := &loopruntimev1.OwnershipRoot{}
		err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, root)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("read root %s: %w", name, err)
		}
		out = append(out, pendingRoot{name: name, routing: err == nil && routingUnits[root.Spec.Unit]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].routing != out[j].routing {
			return out[i].routing
		}
		return out[i].name < out[j].name
	})
	return out, nil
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
