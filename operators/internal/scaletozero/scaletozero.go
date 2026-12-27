// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package scaletozero moves a server in and out of HTTP at zero through its canonical
// ScaledObject, the one the operator writes for every workload (plan sections 6.2 and 6.8,
// formal/delivery/ApplyDesign.tla). The HTTP add-on never writes a ScaledObject of its own
// for an InterceptorRoute, so the chain of scale is the same on the way in and on the way out,
// and the Deployment, its Service and its ScaledObject keep their UIDs.
package scaletozero

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// Routers tells what every router of the cell serves.
type Routers interface {
	// ServesService returns nil when every router routes rule on entryPoint to Service
	// namespace/service through an enabled route that wins over the others of that rule.
	ServesService(ctx context.Context, namespace, rule, entryPoint, service string) error
}

// App names the objects of one server in Namespace.
type App struct {
	Namespace string
	// Name is the Deployment's, and its Service's.
	Name string
	// IngressRoute is the app's route, one rule per host, on EntryPoint.
	IngressRoute string
	EntryPoint   string
	// Interceptor is the Service of Namespace that leads to the add-on's interceptor.
	Interceptor string
	// InterceptorRoute is the app's InterceptorRoute as rendered.
	InterceptorRoute *unstructured.Unstructured
	// Trigger is the HTTP trigger of the ScaledObject (external-push to the add-on's scaler).
	Trigger map[string]any
	// Max is the most replicas at zero, and Cooldown the seconds KEDA waits before zero.
	Max, Cooldown int64
}

// Bounds are the ScaledObject's configuration outside HTTP at zero.
type Bounds struct {
	Min, Max int64
	Triggers []any
}

// Mode drives the entries and exits of HTTP at zero.
type Mode struct {
	Writer  *barrier.Writer
	Reader  client.Reader
	Chain   scalebounds.Chain
	Routers Routers
	// Probe sends a request through the interceptor with the app's route header and returns
	// nil when the app answers it.
	Probe func(ctx context.Context, app App) error
	// Pending counts the requests of the app every interceptor replica still holds or
	// forwards (the add-on's /queue on its admin port).
	Pending func(ctx context.Context, app App) (int64, error)
}

// InterceptorRouteGVK is the kind keda-add-ons-http 0.16.1 routes and counts requests by.
var InterceptorRouteGVK = schema.GroupVersionKind{Group: "http.keda.sh", Version: "v1beta1", Kind: "InterceptorRoute"}

var ingressRouteGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"}

// ErrNotYet: a condition of the next step does not hold yet; the caller steps again later.
var ErrNotYet = errors.New("scaletozero: the next step waits")

// state is one read of the app's objects, all from the API server.
type state struct {
	so, ingress, route *unstructured.Unstructured
}

func (m Mode) read(ctx context.Context, app App) (state, error) {
	var st state
	so, err := scalebounds.ScaledObjectOf(ctx, m.Reader, app.Namespace, app.Name)
	if err != nil {
		return st, fmt.Errorf("scaletozero: %w", err)
	}
	if so == nil {
		return st, fmt.Errorf("scaletozero: deployment %s/%s has no ScaledObject %s", app.Namespace, app.Name, scalebounds.ScaledObjectName(app.Name))
	}
	st.so = so
	st.ingress = &unstructured.Unstructured{}
	st.ingress.SetGroupVersionKind(ingressRouteGVK)
	if err := m.Reader.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.IngressRoute}, st.ingress); err != nil {
		return st, fmt.Errorf("scaletozero: read IngressRoute %s/%s: %w", app.Namespace, app.IngressRoute, err)
	}
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(InterceptorRouteGVK)
	err = m.Reader.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.InterceptorRoute.GetName()}, route)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return st, fmt.Errorf("scaletozero: read InterceptorRoute %s/%s: %w", app.Namespace, app.InterceptorRoute.GetName(), err)
	default:
		st.route = route
	}
	return st, nil
}

// rules are the match rules of the IngressRoute's routes, and leadsTo tells whether every one
// of them sends to Service service alone.
func rules(ingress *unstructured.Unstructured) ([]string, error) {
	routes, _, err := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	if err != nil || len(routes) == 0 {
		return nil, fmt.Errorf("scaletozero: IngressRoute %s/%s has no routes: %v", ingress.GetNamespace(), ingress.GetName(), err)
	}
	out := make([]string, 0, len(routes))
	for _, r := range routes {
		match, _ := r.(map[string]any)["match"].(string)
		out = append(out, match)
	}
	return out, nil
}

func leadsTo(ingress *unstructured.Unstructured, service string) bool {
	routes, _, _ := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	for _, r := range routes {
		services, _ := r.(map[string]any)["services"].([]any)
		if len(services) != 1 {
			return false
		}
		if name, _ := services[0].(map[string]any)["name"].(string); name != service {
			return false
		}
	}
	return len(routes) > 0
}

// routeTo writes the IngressRoute with every route sent to service, conditional on the
// resourceVersion read: a write decided on an older read conflicts.
func (m Mode) routeTo(ctx context.Context, ingress *unstructured.Unstructured, service string) error {
	next := ingress.DeepCopy()
	routes, _, _ := unstructured.NestedSlice(next.Object, "spec", "routes")
	for _, r := range routes {
		route := r.(map[string]any)
		port := int64(8080)
		if services, _ := route["services"].([]any); len(services) > 0 {
			if p, ok := services[0].(map[string]any)["port"].(int64); ok {
				port = p
			}
		}
		route["services"] = []any{map[string]any{"name": service, "port": port}}
	}
	if err := unstructured.SetNestedSlice(next.Object, routes, "spec", "routes"); err != nil {
		return err
	}
	_, err := m.Writer.Update(ctx, next)
	return err
}

// served checks that every router routes every rule of the IngressRoute to service.
func (m Mode) served(ctx context.Context, app App, ingress *unstructured.Unstructured, service string) error {
	rs, err := rules(ingress)
	if err != nil {
		return err
	}
	for _, rule := range rs {
		if err := m.Routers.ServesService(ctx, app.Namespace, rule, app.EntryPoint, service); err != nil {
			return fmt.Errorf("%w: %v", ErrNotYet, err)
		}
	}
	return nil
}

func hasTrigger(so *unstructured.Unstructured, trigger map[string]any) bool {
	list, _, _ := unstructured.NestedSlice(so.Object, "spec", "triggers")
	for _, t := range list {
		if reflect.DeepEqual(t, trigger) {
			return true
		}
	}
	return false
}

// configure writes the ScaledObject's bounds and triggers, conditional on the
// resourceVersion read, when they differ from what is stored.
func (m Mode) configure(ctx context.Context, so *unstructured.Unstructured, minReplicas, maxReplicas int64, triggers []any, cooldown int64) (bool, error) {
	next := so.DeepCopy()
	spec, _, _ := unstructured.NestedMap(next.Object, "spec")
	spec["minReplicaCount"] = minReplicas
	spec["maxReplicaCount"] = maxReplicas
	spec["triggers"] = runtimeCopy(triggers)
	if cooldown > 0 {
		spec["cooldownPeriod"] = cooldown
	}
	if err := unstructured.SetNestedMap(next.Object, spec, "spec"); err != nil {
		return false, err
	}
	if reflect.DeepEqual(next.Object["spec"], so.Object["spec"]) {
		return false, nil
	}
	_, err := m.Writer.Update(ctx, next)
	return true, err
}

func runtimeCopy(triggers []any) []any {
	u := &unstructured.Unstructured{Object: map[string]any{"t": triggers}}
	out, _, _ := unstructured.NestedSlice(u.DeepCopy().Object, "t")
	return out
}

// Enter takes one step of the way into HTTP at zero and reports whether the app is there.
// Every call reads the objects again, so an interrupted entry resumes where it stopped. The
// order is the model's (ApplyDesign.tla, mode http0):
//  1. apply the InterceptorRoute;
//  2. prove the interceptor routes the app (GRouteAfterTable);
//  3. move the route to the interceptor;
//  4. wait until every router serves it;
//  5. read the route again, prove the interceptor again, and only then write minimum 0 with
//     the HTTP trigger (GMinAfterRoute), so the capacity of the route still on the Service
//     holds until nothing is sent there.
func (m Mode) Enter(ctx context.Context, app App) (bool, error) {
	st, err := m.read(ctx, app)
	if err != nil {
		return false, err
	}
	if st.route == nil {
		_, err := m.Writer.Create(ctx, app.InterceptorRoute.DeepCopy())
		return false, err
	}
	if !leadsTo(st.ingress, app.Interceptor) {
		if err := m.Probe(ctx, app); err != nil {
			return false, fmt.Errorf("%w: the interceptor does not route %s/%s yet: %v", ErrNotYet, app.Namespace, app.Name, err)
		}
		return false, m.routeTo(ctx, st.ingress, app.Interceptor)
	}
	if err := m.served(ctx, app, st.ingress, app.Interceptor); err != nil {
		return false, err
	}
	if minReplicas, _, _ := unstructured.NestedInt64(st.so.Object, "spec", "minReplicaCount"); minReplicas == 0 && hasTrigger(st.so, app.Trigger) {
		return true, nil
	}
	// Defense in depth: someone can edit an IngressRoute by hand, and the model has no such
	// actor. The read above is this call's; the probe is fresh.
	if err := m.Probe(ctx, app); err != nil {
		return false, fmt.Errorf("%w: the interceptor stopped routing %s/%s: %v", ErrNotYet, app.Namespace, app.Name, err)
	}
	_, err = m.configure(ctx, st.so, 0, app.Max, []any{app.Trigger}, app.Cooldown)
	return false, err
}

// Leave takes one step of the way out of HTTP at zero, to bounds, and reports whether the app
// is there. The order is the model's:
//  1. write the minimum of bounds, keeping the HTTP trigger while the route is on the
//     interceptor (GWakeFirst);
//  2. certify the floor: the Deployment's scale is at the minimum, and a write of an older
//     configuration conflicts (GFenceFresh, scalebounds.Chain.CertifyFloor);
//  3. once the floor's replicas are available, move the route back to the app's Service and
//     wait until every router serves it;
//  4. drop the HTTP trigger;
//  5. remove the InterceptorRoute once no interceptor replica holds a request of the app
//     (GDropAfterRoute): its removal drops the add-on's counter.
func (m Mode) Leave(ctx context.Context, app App, to Bounds) (bool, error) {
	if to.Min < 1 {
		return false, fmt.Errorf("scaletozero: leaving HTTP at zero needs a minimum of at least 1, got %d", to.Min)
	}
	st, err := m.read(ctx, app)
	if err != nil {
		return false, err
	}
	onInterceptor := !leadsTo(st.ingress, app.Name)
	if onInterceptor {
		triggers := append(runtimeCopy(to.Triggers), app.Trigger)
		if changed, err := m.configure(ctx, st.so, to.Min, to.Max, triggers, 0); changed || err != nil {
			return false, err
		}
		// The step went on only because the ScaledObject read holds to.Min, the floor
		// CertifyFloor certifies; the operator is the only writer of the ScaledObject.
		// The model reads the capacity before the fence (FenceForService) and again right
		// before the route moves (RouteToService): the floor is the count the Deployment is
		// scaled to, not the replicas that serve. The fence writes an annotation, which starts
		// a generation of the Deployment with the same pods, so the read after it accepts the
		// controller's report of the generation the read before it saw.
		seen, err := m.available(ctx, app, int32(to.Min), 0)
		if err != nil {
			return false, err
		}
		floor, err := m.Chain.CertifyFloor(ctx, app.Namespace, app.Name)
		if err != nil {
			return false, err
		}
		if _, err := m.available(ctx, app, floor, seen); err != nil {
			return false, err
		}
		return false, m.routeTo(ctx, st.ingress, app.Name)
	}
	if err := m.served(ctx, app, st.ingress, app.Name); err != nil {
		return false, err
	}
	if changed, err := m.configure(ctx, st.so, to.Min, to.Max, to.Triggers, 0); changed || err != nil {
		return false, err
	}
	if st.route != nil {
		pending, err := m.Pending(ctx, app)
		if err != nil {
			return false, fmt.Errorf("%w: the interceptor's requests of %s/%s cannot be counted: %v", ErrNotYet, app.Namespace, app.Name, err)
		}
		if pending > 0 {
			return false, fmt.Errorf("%w: the interceptor still holds %d requests of %s/%s", ErrNotYet, pending, app.Namespace, app.Name)
		}
		uid, rv := st.route.GetUID(), st.route.GetResourceVersion()
		err = m.Writer.Client.Delete(ctx, st.route, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		if apierrors.IsNotFound(err) {
			err = nil
		}
		return false, err
	}
	return true, nil
}

// available returns the Deployment's generation once floor replicas of the app's Deployment
// are available, as its controller reported them for that generation, or for generation since
// and later when since is set.
func (m Mode) available(ctx context.Context, app App, floor int32, since int64) (int64, error) {
	dep := &appsv1.Deployment{}
	if err := m.Reader.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.Name}, dep); err != nil {
		return 0, fmt.Errorf("scaletozero: read deployment %s/%s: %w", app.Namespace, app.Name, err)
	}
	reported := dep.Generation
	if since > 0 {
		reported = since
	}
	if dep.Status.ObservedGeneration < reported || dep.Status.AvailableReplicas < floor {
		return 0, fmt.Errorf("%w: deployment %s/%s has %d of %d replicas available (generation %d reported, %d wanted)", ErrNotYet,
			app.Namespace, app.Name, dep.Status.AvailableReplicas, floor, dep.Status.ObservedGeneration, reported)
	}
	return dep.Generation, nil
}
