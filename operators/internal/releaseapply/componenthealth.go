// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// Component is one long-running component of the intent's revision, as the pass that
// certifies it applied it: one workload root of the snapshot.
type Component struct {
	// Name is the component's name in status.components.
	Name    string
	Role    health.Role
	Release *loopruntimev1.EnvironmentRelease
	// Root is the workload root of the snapshot, and Owner the OwnershipRoot the record holds
	// for it, whose UID every object of the component has as controller.
	Root  celldelivery.SnapshotRoot
	Owner *loopruntimev1.OwnershipRoot
	// Objects are the objects of the workload root as this pass applied them, after Prepare.
	Objects []*unstructured.Unstructured
	// Routes are the IngressRoutes this pass applied that send requests to the component's
	// Service: those of the routes root that refers to the workload, and of the domain roots
	// that refer to that routes root. RouteDigest identifies them (RouteDigest).
	Routes      []*unstructured.Unstructured
	RouteDigest string
	// AppRoutes are every IngressRoute this pass applied for the routes and domain roots that
	// refer to the workload, wherever they send requests: a revision that pauses the component
	// sends each of them to the paused responder (pauseRule).
	AppRoutes []*unstructured.Unstructured
	// Health is the release the component is certified for.
	Health health.Release
	// Served is what the cell's routers must serve for the component's routes to be proven:
	// every host of its stable routes, answered by its own instance. It is nil when no route
	// leads to this instance (the confirmed one still serves, or none was declared) or the
	// routes cannot be probed, and Unserved says why: no prover can then prove its route.
	Served   *routes.Served
	Unserved string
}

// Object returns the object of the component of the kind given, or nil.
func (c Component) Object(kind string) *unstructured.Unstructured {
	for _, o := range c.Objects {
		if o.GetKind() == kind {
			return o
		}
	}
	return nil
}

// ComponentRule decides the health of one component. A rule's error is one a later pass may
// not repeat (a read that failed); a component that is not ready is a Result, not an error.
type ComponentRule interface {
	Evaluate(ctx context.Context, c Component) (health.Result, error)
}

// ErrRouteNotProven is what a RouteProver answers while it cannot prove the route yet.
var ErrRouteNotProven = errors.New("the route of the component is not proven")

// RouteProver proves the route of a server (B27): a request with the route's host and SNI,
// through the cell's routers, answered through the routes of c.RouteDigest by the
// Deployment and Service of exp. It returns the proof, or an error that wraps
// ErrRouteNotProven while the route does not serve them yet; any other error is a failure to
// ask.
type RouteProver interface {
	Prove(ctx context.Context, c Component, exp health.Expectation) (health.RouteProof, error)
}

// RoleOf is the role of a workload root of the snapshot, the one its rule is chosen by. Every
// workload root has one, so no long-running component is ever left out of the certification.
func RoleOf(r celldelivery.SnapshotRoot) health.Role {
	floor := int64(0)
	if r.MinReplicas != nil {
		floor = *r.MinReplicas
	}
	switch {
	case r.Role == celldelivery.RoleServer && r.Delivery == celldelivery.DeliveryProgressive:
		return health.RoleServerCanary
	case r.Role == celldelivery.RoleServer && floor == 0:
		return health.RoleServerAtZero
	case r.Role == celldelivery.RoleServer:
		return health.RoleServerDirect
	case floor == 0:
		return health.RoleWorkerAtZero
	}
	return health.RoleWorkerReplicas
}

// replicaRule is the rule of the roles health.Evaluate decides: a server delivered directly
// and a worker with replicas. It reads the component with health.Reader, whose dry run of the
// Deployment goes under the field manager of the objects' applies, and takes the identity of
// the Deployment and the Service from the objects the component's root controls: an object of
// the same name another owner holds is not the component (health.ReasonWorkloadReplaced).
type replicaRule struct {
	applier *Applier
}

func (r replicaRule) Evaluate(ctx context.Context, c Component) (health.Result, error) {
	exp := health.Expectation{Component: c.Name, Role: c.Role, Release: c.Health, RouteDigest: c.RouteDigest}
	if c.Root.MinReplicas != nil {
		exp.MinReplicas = int32(min(*c.Root.MinReplicas, int64(^uint32(0)>>1)))
	}
	unknown := func(reason health.Reason, format string, args ...any) (health.Result, error) {
		return health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown, Reason: reason,
			Message: fmt.Sprintf(format, args...)}, nil
	}
	// A component the canonical ScaledObject scales is read against the floor the scale chain
	// certified: after a resume or another change of its bounds, never before.
	floor, uncertified, err := r.applier.floorRule(ctx, c, exp.MinReplicas)
	if err != nil {
		return health.Result{}, err
	}
	if uncertified != nil {
		return *uncertified, nil
	}
	exp.MinReplicas = floor
	dep := c.Object("Deployment")
	if dep == nil {
		return unknown(health.ReasonWorkloadNotFound, "the revision applies no Deployment for %s", c.Name)
	}
	target := health.Target{Namespace: c.Release.Namespace, Deployment: dep.GetName(), Release: c.Health, Applied: dep}
	if c.Role == health.RoleServerDirect {
		svc := c.Object("Service")
		if svc == nil {
			return unknown(health.ReasonServiceNotFound, "the revision applies no Service for server %s", c.Name)
		}
		target.Service = svc.GetName()
	}
	obs, err := health.Reader{Client: r.applier.Client, FieldOwner: FieldManagerObjects}.Read(ctx, target)
	if err != nil {
		return health.Result{}, fmt.Errorf("read the health of component %s: %w", c.Name, err)
	}
	if obs.Deployment != nil && controlledBy(obs.Deployment.OwnerReferences, c.Owner.UID) {
		exp.DeploymentUID = obs.Deployment.UID
	}
	if obs.Service != nil && controlledBy(obs.Service.OwnerReferences, c.Owner.UID) {
		exp.ServiceUID = obs.Service.UID
	}
	res := health.Evaluate(exp, obs)
	// The route is asked about only once nothing but its proof keeps the server from Ready: a
	// prover that cannot answer never hides what the Deployment and the Service say.
	if res.Reason != health.ReasonRouteNotProven || r.applier.Routes == nil {
		return res, nil
	}
	proof, err := r.applier.Routes.Prove(ctx, c, exp)
	switch {
	case errors.Is(err, ErrRouteNotProven):
		// Why the route is not proven: the status keeps only the reason, which every pass
		// would otherwise rewrite with the probe's last answer.
		log.FromContext(ctx).V(1).Info("the route of a server is not proven", "component", c.Name, "why", err.Error())
		return res, nil
	case err != nil:
		return health.Result{}, fmt.Errorf("prove the route of component %s: %w", c.Name, err)
	}
	obs.Evidence.RouteProven = proof
	return health.Evaluate(exp, obs), nil
}

// ReplicaRule is the rule the applier certifies a server delivered directly and a worker with
// replicas with, for a rule of another role that needs the same reading of a Deployment.
func (a *Applier) ReplicaRule() ComponentRule { return replicaRule{applier: a} }

// controlledBy: one of refs is the controller reference to uid.
func controlledBy(refs []metav1.OwnerReference, uid types.UID) bool {
	return uid != "" && slices.ContainsFunc(refs, func(r metav1.OwnerReference) bool {
		return r.UID == uid && r.Controller != nil && *r.Controller
	})
}

// rule is the rule of a role: the Applier's own, else the replica rule for the roles
// health.Evaluate decides, else none.
func (a *Applier) rule(role health.Role) ComponentRule {
	if r, ok := a.Rules[role]; ok {
		return r
	}
	if role == health.RoleServerDirect || role == health.RoleWorkerReplicas {
		return a.ReplicaRule()
	}
	return nil
}

// RouteDigest identifies a set of IngressRoutes by what decides where a request goes: the
// name and the spec of each (hosts, TLS, rules, middlewares, destination and port). Its order
// does not matter.
func RouteDigest(routes []*unstructured.Unstructured) (string, error) {
	type route struct {
		Name string `json:"name"`
		Spec any    `json:"spec"`
	}
	all := make([]route, 0, len(routes))
	for _, r := range routes {
		all = append(all, route{Name: r.GetNamespace() + "/" + r.GetName(), Spec: r.Object["spec"]})
	}
	slices.SortFunc(all, func(a, b route) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.Marshal(all)
	if err != nil {
		return "", fmt.Errorf("digest of the routes: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// componentsOf returns the long-running components of the snapshot, one per workload root,
// with the objects this pass applied and the routes that lead to each one's Service: the
// stable routes, or while the confirmed instance serves them, the preview twins of the
// candidate's own (celldelivery.PreviewTwins), asked on previewPort.
func componentsOf(release *loopruntimev1.EnvironmentRelease, snap celldelivery.Snapshot, owners map[string]*loopruntimev1.OwnershipRoot,
	applied map[string][]*unstructured.Unstructured, objects []celldelivery.SnapshotObject, p celldelivery.Placement, rec roots.Record,
	previewPort string) ([]Component, error) {
	byName := map[string]celldelivery.SnapshotRoot{}
	for _, r := range snap.Roots {
		byName[r.Name] = r
	}
	// The routes roots of each workload, and the domain roots of each routes root.
	routesOf := map[string][]string{}
	for _, r := range snap.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitRoutes && len(r.RefersTo) == 1 {
			routesOf[r.RefersTo[0]] = append(routesOf[r.RefersTo[0]], r.Name)
		}
	}
	for _, r := range snap.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitDomain || len(r.RefersTo) != 1 {
			continue
		}
		routes := byName[r.RefersTo[0]]
		if len(routes.RefersTo) == 1 {
			routesOf[routes.RefersTo[0]] = append(routesOf[routes.RefersTo[0]], r.Name)
		}
	}
	rel := health.Release{Environment: Environment(release), Epoch: release.Spec.Epoch, Revision: release.Spec.Revision}
	var out []Component
	for _, r := range snap.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		c := Component{Name: componentName(r, byName), Role: RoleOf(r), Release: release, Root: r, Owner: owners[r.Name],
			Objects: applied[r.Name], Health: rel}
		if svc := c.Object("Service"); svc != nil {
			// The routes lead to the Service of the serving instance (celldelivery.Rewrite): the
			// confirmed one until the promotion, so a candidate's routes, its own or kept from the
			// revision before, name that instance's Service and not the candidate's (#1964).
			served := svc.GetName()
			if base, ok := serviceBase(snap, r.Name); ok {
				served = celldelivery.InstanceName(base, p.Serving[r.Name])
			}
			for _, root := range routesOf[r.Name] {
				for _, o := range applied[root] {
					if o.GetKind() == "IngressRoute" && routesTo(o, served) {
						c.Routes = append(c.Routes, o)
					}
				}
			}
			// The candidate's own instance is proven through its twins, and their digest is
			// the one its proof is bound to.
			if twins := previewRoutesOf(applied[r.Name], svc.GetName()); p.Serving[r.Name] != p.Roots[r.Name] && len(twins) > 0 {
				c.Routes = twins
			}
		}
		for _, root := range routesOf[r.Name] {
			for _, o := range applied[root] {
				if o.GetKind() == "IngressRoute" {
					c.AppRoutes = append(c.AppRoutes, o)
				}
			}
		}
		if len(c.Routes) > 0 {
			digest, err := RouteDigest(c.Routes)
			if err != nil {
				return nil, err
			}
			c.RouteDigest = digest
		}
		if err := c.serve(release.Namespace, snap, objects, p, rec, routesOf[r.Name], previewPort); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// serve sets what the routers must serve for c's routes to be proven, from the objects of
// its workload root and of the routes and domain roots that lead to it, as this pass applies
// them. Only the instance the routes lead to can be proven through them: while the confirmed
// instance still serves, an answer through the routes is the confirmed instance's, and says
// nothing of this one. The candidate's own instance is then proven through its preview twins,
// on previewPort, when the pass derived them.
func (c *Component) serve(namespace string, snap celldelivery.Snapshot, objects []celldelivery.SnapshotObject, p celldelivery.Placement,
	rec roots.Record, routeRoots []string, previewPort string) error {
	candidate := p.Serving[c.Root.Name] != p.Roots[c.Root.Name]
	if candidate && (previewPort == "" || !slices.ContainsFunc(objects, func(o celldelivery.SnapshotObject) bool {
		return o.Root == c.Root.Name && o.Manifest["kind"] == "IngressRoute"
	})) {
		c.Unserved = "the routes lead to the confirmed instance"
		return nil
	}
	mine := map[string]bool{c.Root.Name: true}
	for _, r := range routeRoots {
		mine[r] = true
	}
	var own []celldelivery.SnapshotObject
	for _, o := range objects {
		if mine[o.Root] {
			own = append(own, o)
		}
	}
	var served []routes.Served
	var err error
	if candidate {
		served, err = PreviewRoutes(namespace, snap, own, p, rec, previewPort)
	} else {
		served, err = ServedRoutes(namespace, snap, own, p, rec)
	}
	switch {
	case errors.Is(err, ErrRouteNotProvable):
		c.Unserved = err.Error()
		return nil
	case err != nil:
		return fmt.Errorf("the routes of component %s: %w", c.Name, err)
	case len(served) != 1:
		c.Unserved = fmt.Sprintf("%d routes lead to the instance, want one", len(served))
		return nil
	}
	c.Served = &served[0]
	return nil
}

// certifiable says why the long-running components of a snapshot, one per workload root,
// could never be recorded in status.components, or nil: more of them than the status holds,
// or two under one name, which the status keys its entries by.
func certifiable(snap celldelivery.Snapshot) error {
	byName := map[string]celldelivery.SnapshotRoot{}
	for _, r := range snap.Roots {
		byName[r.Name] = r
	}
	names := map[string]string{}
	for _, r := range snap.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		name := componentName(r, byName)
		if other, ok := names[name]; ok {
			return fmt.Errorf("workloads %s and %s are both component %s, which the status records once", other, r.Name, name)
		}
		names[name] = r.Name
	}
	if len(names) > loopruntimev1.MaxReleaseComponents {
		return fmt.Errorf("the revision declares %d long-running components, and the status of a release holds at most %d",
			len(names), loopruntimev1.MaxReleaseComponents)
	}
	return nil
}

// componentName is the name of the component root a workload root refers to, the name the
// customer gave the component; the workload root's own name when it refers to no single one.
func componentName(r celldelivery.SnapshotRoot, byName map[string]celldelivery.SnapshotRoot) string {
	if len(r.RefersTo) == 1 && byName[r.RefersTo[0]].Unit == loopruntimev1.OwnershipUnitComponent {
		return r.RefersTo[0]
	}
	return r.Name
}

// serviceBase is the snapshot's name of the Service of workload root, before the cell names
// it per instance.
func serviceBase(snap celldelivery.Snapshot, root string) (string, bool) {
	for _, o := range snap.Objects {
		if o.Root == root && o.Manifest["kind"] == "Service" && o.Manifest["apiVersion"] == "v1" {
			name, _, _ := unstructured.NestedString(o.Manifest, "metadata", "name")
			return name, name != ""
		}
	}
	return "", false
}

// previewRoutesOf are the preview twins among the objects of a workload root, the only
// IngressRoutes one holds, that send requests to the Service named.
func previewRoutesOf(objects []*unstructured.Unstructured, service string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, o := range objects {
		if o.GetKind() == "IngressRoute" && routesTo(o, service) {
			out = append(out, o)
		}
	}
	return out
}

// routesTo: a route of the IngressRoute sends requests to the Service named.
func routesTo(ingressRoute *unstructured.Unstructured, service string) bool {
	routes, _, _ := unstructured.NestedSlice(ingressRoute.Object, "spec", "routes")
	for _, route := range routes {
		m, ok := route.(map[string]any)
		if !ok {
			continue
		}
		services, _, _ := unstructured.NestedSlice(m, "services")
		for _, s := range services {
			if sm, ok := s.(map[string]any); ok && sm["name"] == service && (sm["kind"] == nil || sm["kind"] == "Service") {
				return true
			}
		}
	}
	return false
}

// How soon the effects read the health of a revision again (nextRead). Neither decides
// anything: each only schedules the next read.
const (
	healthRetry   = 2 * time.Second
	healthRecheck = 30 * time.Second
)

// certify decides the health of every long-running component of the revision on this pass,
// records it in status.components with the Ready condition Certify sets from it, through the
// barrier like every status write, and schedules the next read. A revision that holds no root
// at all (empty) is Empty (certifyEmpty). A revision with roots and no long-running component
// is not certified here: it keeps definitions, which have states of their own (§6.3).
func (a *Applier) certify(ctx context.Context, release *loopruntimev1.EnvironmentRelease, components []Component, empty bool) (reconcile.Result, error) {
	if empty {
		return a.certifyEmpty(ctx, release)
	}
	if len(components) == 0 {
		return a.restateAfter(ctx, release)
	}
	intent := release.Status.Intent
	if intent == nil {
		return reconcile.Result{}, fmt.Errorf("certify release %s/%s: the status holds no intent", release.Namespace, release.Name)
	}
	st := *release.Status.DeepCopy()
	st.Components = make([]loopruntimev1.ComponentStatus, 0, len(components))
	declared := make([]string, 0, len(components))
	for _, c := range components {
		declared = append(declared, c.Name)
		res := health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown, Reason: health.ReasonUnsupportedRole,
			Message: fmt.Sprintf("role %s has no rule in this operator", c.Role)}
		// A component the revision pauses is decided by the pause, whatever its role: it is
		// Paused once the pause is certified, which certifies the revision as Ready does.
		paused, perr := c.pausedBy()
		rule := a.rule(c.Role)
		switch {
		case perr != nil:
			rule = nil
			res = health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown,
				Reason: health.ReasonInvalidExpectation, Message: perr.Error()}
		case paused:
			rule = pauseRuleOf{applier: a}
		}
		if rule != nil {
			if c.Owner == nil {
				return reconcile.Result{}, fmt.Errorf("certify component %s: its root is not on record", c.Name)
			}
			r, err := rule.Evaluate(ctx, c)
			if err != nil {
				// The component cannot be read now: it is Unknown with the error as its
				// message, and the others are still recorded. The error is not returned: the
				// reconciler's backoff would keep the others' status up to minutes older.
				// The next read comes at the slow pace, so an error that lasts (a missing
				// permission, a prover that is down) does not repeat the whole pass every
				// few seconds.
				log.FromContext(ctx).Error(err, "the health of a component cannot be read", "component", c.Name,
					"release", release.Namespace+"/"+release.Name)
				r = health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown,
					Reason: health.Reason(ReasonHealthUnreadable), Message: err.Error()}
			}
			res = r
		}
		st.Components = append(st.Components, componentStatus(c, res, *intent))
	}
	// The objects the revision writes on a root it shares with the confirmed revision, which
	// Confirm writes again, are checked on every pass: another owner can take one between two
	// certifications of the same revision. A check that cannot run certifies nothing, and is not returned, for the
	// same reason as a health that cannot be read.
	deferred, err := a.DeferredRefusal(ctx, release)
	if err != nil {
		log.FromContext(ctx).Error(err, "the deferred objects of the revision cannot be checked",
			"release", release.Namespace+"/"+release.Name)
		deferred = fmt.Sprintf("its deferred objects cannot be checked: %v", err)
	}
	Certify(release, &st, declared, deferred)
	// The pass may have prepared a candidate that only the record names yet: the same write
	// names it, and the next pass starts at once, as after restateAfter.
	restated, err := a.restate(ctx, release, &st)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !equality.Semantic.DeepEqual(st, release.Status) {
		if err := a.RecordStatus(ctx, release, st); err != nil {
			return reconcile.Result{}, err
		}
	}
	if restated {
		return reconcile.Result{RequeueAfter: nextStep}, nil
	}
	return reconcile.Result{RequeueAfter: a.nextRead(st.Components)}, nil
}

// certifyEmpty records an empty revision as Empty (CertifyEmpty), with no component. The pass
// that calls it prepared the revision first (rootsOf), so the record names it, as the
// candidate or as the confirmed one, and the same write restates the record.
func (a *Applier) certifyEmpty(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	st := *release.Status.DeepCopy()
	st.Components = nil
	CertifyEmpty(release, &st)
	if _, err := a.restate(ctx, release, &st); err != nil {
		return reconcile.Result{}, err
	}
	if equality.Semantic.DeepEqual(st, release.Status) {
		return reconcile.Result{RequeueAfter: healthRecheck}, nil
	}
	switch err := a.RecordStatus(ctx, release, st); {
	case errors.Is(err, barrier.ErrApplyConflict):
		return reconcile.Result{RequeueAfter: nextStep}, nil
	case err != nil:
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: nextStep}, nil
}

// ReasonHealthUnreadable is the reason of a component whose health the operator could not
// read; the message says why.
const ReasonHealthUnreadable = "HealthUnreadable"

// nextRead is how soon the health is read again: soon while a component is on its way, or
// its observation could not decide; at the slower pace once every component is Ready, and
// while what keeps one from Ready is not something the next seconds change (a role with no
// rule, a stalled workload, a route no prover is there to prove).
func (a *Applier) nextRead(components []loopruntimev1.ComponentStatus) time.Duration {
	for _, c := range components {
		switch {
		case c.Reason == string(health.ReasonRouteNotProven) && a.Routes == nil:
		case c.State == loopruntimev1.ComponentProgressing,
			c.State == loopruntimev1.ComponentUnknown && c.Reason == string(health.ReasonChangedDuringReading):
			return healthRetry
		}
	}
	return healthRecheck
}

// componentStatus is the observation of one component for the intent. A result made for
// another release than the intent's is recorded as Unknown: it certifies nothing.
func componentStatus(c Component, res health.Result, intent loopruntimev1.ReleaseIntent) loopruntimev1.ComponentStatus {
	state, reason, message := loopruntimev1.ComponentState(res.Status), string(res.Reason), res.Message
	if res.Component != c.Name || res.Release != c.Health || c.Health.Epoch != intent.Epoch || c.Health.Revision != intent.Revision {
		state, reason = loopruntimev1.ComponentUnknown, string(health.ReasonInvalidExpectation)
		message = fmt.Sprintf("the rule of %s answered for component %s of %s", c.Name, res.Component, res.Release)
	}
	switch state {
	case loopruntimev1.ComponentReady, loopruntimev1.ComponentProgressing, loopruntimev1.ComponentStalled, loopruntimev1.ComponentUnknown,
		loopruntimev1.ComponentPaused:
	default:
		state, reason, message = loopruntimev1.ComponentUnknown, string(health.ReasonInvalidExpectation), fmt.Sprintf("the rule of %s answered state %q", c.Name, res.Status)
	}
	if reason == "" {
		reason = string(health.ReasonInvalidExpectation)
	}
	return loopruntimev1.ComponentStatus{
		Name: c.Name, Role: string(c.Role), Epoch: intent.Epoch, Revision: intent.Revision, Generation: intent.Generation,
		State: state, Reason: reason, Message: truncate(message, maxComponentMessage),
	}
}

// maxComponentMessage is the bound the CRD puts on a component's message.
const maxComponentMessage = 256
