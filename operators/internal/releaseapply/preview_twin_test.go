// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	previewPort      = "9002"
	previewTLSOption = "preview"
	routerNamespace  = "traefik"
	appHost          = "app.apps.example.com"
)

// withPreview is the fixture's applier with the routers' preview entry point set, as the
// cell operator's flags set it.
func withPreview(f *componentFixture) *componentFixture {
	f.applier.PreviewPort, f.applier.PreviewTLSOption, f.applier.RouterNamespace = previewPort, previewTLSOption, routerNamespace
	return f
}

// twinRouters stands for routers that serve the stable route of appHost from the instance of
// stable, and the preview twin of each instance from that instance, the revision of which
// instances says.
func twinRouters(stable int64, instances map[string]int64) *routers {
	return &routers{answer: func(route routes.Served) error {
		if !slices.Equal(route.Hosts, []string{appHost}) {
			return fmt.Errorf("%w: no route of %v", routes.ErrNotConverged, route.Hosts)
		}
		switch {
		case route.Instance == "" && route.Port == "" && route.Revision == stable:
			return nil
		case route.Instance != "" && route.Port == previewPort && instances[route.Instance] == route.Revision:
			return nil
		}
		return fmt.Errorf("%w: answered from another instance", routes.ErrNotConverged)
	}}
}

// stableAndTwins are the IngressRoutes of namespace, the preview twins apart.
func stableAndTwins(t *testing.T, namespace string) (stable, twins []unstructured.Unstructured) {
	t.Helper()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"})
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	for _, o := range list.Items {
		eps, _, _ := unstructured.NestedStringSlice(o.Object, "spec", "entryPoints")
		if celldelivery.IsPreview(eps) {
			twins = append(twins, o)
		} else {
			stable = append(stable, o)
		}
	}
	return stable, twins
}

// untilRevision reconciles until status.components holds revision's component, and returns it.
func (f *componentFixture) untilRevision(t *testing.T, revision int64, done func(loopruntimev1.ComponentStatus) bool) loopruntimev1.ComponentStatus {
	t.Helper()
	var last loopruntimev1.ComponentStatus
	for range 12 {
		if _, err := f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if st := read(t, f.key).Status; len(st.Components) == 1 && st.Components[0].Revision == revision {
			last = st.Components[0]
			if done(last) {
				return last
			}
		}
	}
	t.Fatalf("no pass recorded the component of revision %d as wanted; last %+v, status %+v", revision, last, read(t, f.key).Status)
	return last
}

func ready(c loopruntimev1.ComponentStatus) bool { return c.State == loopruntimev1.ComponentReady }

// instanceOf is the Deployment and the Service of root's instance.
func instanceOf(t *testing.T, namespace, root string) (*appsv1.Deployment, *corev1.Service) {
	t.Helper()
	dep, ok := deploymentsByRoot(t, namespace)[root]
	if !ok {
		t.Fatalf("no Deployment under root %s", root)
	}
	svc := &corev1.Service{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: celldelivery.InstanceName("app", root)}, svc); err != nil {
		t.Fatalf("the Service of root %s: %v", root, err)
	}
	return &dep, svc
}

// A second revision with an image of its own runs an instance the stable route does not
// lead to until it is confirmed, and the core confirms only a Ready revision (#1967). The
// cell proves that instance through a preview twin of the stable route: on the routers'
// preview entry point only, matching the host and the instance's header, leading to the
// instance's Service and revision Middleware, hung from the instance's root. The routers are
// asked on the preview port with that header, for the revision the instance was created for,
// and the component is Ready with their answer while the stable route still leads to the
// confirmed instance.
func TestACandidateWithAnInstanceOfItsOwnIsProvenThroughItsPreviewTwin(t *testing.T) {
	for _, newRoutes := range []bool{false, true} {
		name := "keeps its routes root"
		if newRoutes {
			name = "has routes of its own"
		}
		t.Run(name, func(t *testing.T) {
			candidate := "app-workload-r2"
			id := celldelivery.InstanceID(candidate)
			r := twinRouters(1, map[string]int64{id: 2})
			prover := &boundProver{inner: releaseapply.RouterProver{Routers: r}}
			f := withPreview(componentFor(t, true, prover))
			ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
			f.passes(t)
			f.rollOut(t, true)
			f.untilRevision(t, 1, ready)
			if _, twins := stableAndTwins(t, ns); len(twins) != 0 {
				t.Fatalf("the first deploy wrote %d preview twins, want none: its own instance serves the stable route", len(twins))
			}
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("confirm revision 1: %v", err)
			}
			f.deliver(t, 2, withImage(t, componentSnapshot(t, ns, true), "registry.example/app@sha256:"+strings.Repeat("b", 64), newRoutes))
			f.untilRevision(t, 2, func(loopruntimev1.ComponentStatus) bool { return true })
			dep, svc := instanceOf(t, ns, candidate)
			f.rollOutInstance(t, dep, svc, "h2", "10.0.0.2")
			comp := f.untilRevision(t, 2, ready)
			if comp.Role != string(health.RoleServerDirect) {
				t.Fatalf("component of revision 2 %+v, want a Ready %s", comp, health.RoleServerDirect)
			}

			stable, twins := stableAndTwins(t, ns)
			for _, s := range stable {
				if got := backendOf(t, s); got != celldelivery.InstanceName("app", "app-workload-r1") {
					t.Fatalf("stable IngressRoute %s leads to %s while revision 1 is confirmed, want revision 1's instance", s.GetName(), got)
				}
			}
			if len(twins) != 1 {
				t.Fatalf("%d preview twins, want one, of the stable route, for the candidate's instance", len(twins))
			}
			twin := twins[0]
			stableNames := []string{}
			for _, s := range stable {
				stableNames = append(stableNames, celldelivery.PreviewRouteName(s.GetName(), id))
			}
			if !slices.Contains(stableNames, twin.GetName()) {
				t.Fatalf("the twin is named %s, want one of %v", twin.GetName(), stableNames)
			}
			if ref := metav1.GetControllerOfNoCopy(&twin); ref == nil || ref.Kind != "OwnershipRoot" || ref.Name != candidate {
				t.Fatalf("the twin's controller is %+v, want the OwnershipRoot of the candidate's instance %s", ref, candidate)
			}
			route := firstRoute(t, twin)
			wantMatch := fmt.Sprintf("Host(`%s`) && Header(`%s`, `%s`)", appHost, celldelivery.InstanceHeader, id)
			if route["match"] != wantMatch {
				t.Fatalf("the twin matches %q, want %q", route["match"], wantMatch)
			}
			if got := backendOf(t, twin); got != svc.Name {
				t.Fatalf("the twin leads to %s, want the candidate's Service %s", got, svc.Name)
			}
			middlewares, _, _ := unstructured.NestedSlice(route, "middlewares")
			if last, _ := middlewares[len(middlewares)-1].(map[string]any)["name"].(string); last != celldelivery.InstanceName("app-revision", candidate) {
				t.Fatalf("the twin's last Middleware is %s, want the candidate's revision Middleware", last)
			}
			if opts, _, _ := unstructured.NestedStringMap(twin.Object, "spec", "tls", "options"); opts["name"] != previewTLSOption || opts["namespace"] != routerNamespace {
				t.Fatalf("the twin's TLS options are %v, want %s of %s", opts, previewTLSOption, routerNamespace)
			}
			// The proof is bound to the twin's digest: the candidate's routes are its twin.
			if got := prover.routesOf(2); !slices.Equal(got, []string{twin.GetName()}) {
				t.Fatalf("revision 2's proof was bound to the routes %v, want the twin %s alone", got, twin.GetName())
			}
			want := routes.Served{Namespace: ns, Hosts: []string{appHost}, Revision: 2, Port: previewPort, Instance: id}
			if !slices.ContainsFunc(r.questionsSoFar(), func(q routes.Served) bool { return slices.Equal(q.Hosts, want.Hosts) && q.Revision == 2 }) {
				t.Fatalf("the routers were asked %+v, want %+v", r.questionsSoFar(), want)
			}
			for _, q := range r.questionsSoFar() {
				if q.Revision == 2 && (q.Namespace != want.Namespace || q.Port != want.Port || q.Instance != want.Instance) {
					t.Fatalf("the routers were asked about revision 2 as %+v, want %+v", q, want)
				}
			}
		})
	}
}

// Without the routers' preview port the cell writes no twin, whatever TLSOption is named: a
// candidate's instance the stable route does not lead to stays RouteNotProven, as before
// #1967.
func TestNoPreviewPortWritesNoTwin(t *testing.T) {
	r := twinRouters(1, map[string]int64{celldelivery.InstanceID("app-workload-r2"): 2})
	f := withPreview(componentFor(t, true, releaseapply.RouterProver{Routers: r}))
	f.applier.PreviewPort = ""
	ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
	f.passes(t)
	f.rollOut(t, true)
	f.untilRevision(t, 1, ready)
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	f.deliver(t, 2, withImage(t, componentSnapshot(t, ns, true), "registry.example/app@sha256:"+strings.Repeat("b", 64), false))
	f.untilRevision(t, 2, func(loopruntimev1.ComponentStatus) bool { return true })
	dep, svc := instanceOf(t, ns, "app-workload-r2")
	f.rollOutInstance(t, dep, svc, "h2", "10.0.0.2")
	comp := f.untilRevision(t, 2, func(c loopruntimev1.ComponentStatus) bool { return c.Reason == string(health.ReasonRouteNotProven) })
	if _, twins := stableAndTwins(t, ns); len(twins) != 0 {
		t.Fatalf("%d preview twins without a preview port, want none (component %+v)", len(twins), comp)
	}
	for _, q := range r.questionsSoFar() {
		if q.Instance != "" || q.Port != "" {
			t.Fatalf("the routers were asked %+v without a preview port, want only the stable route", q)
		}
	}
}

// A revision that keeps the confirmed workload root, scaling it, runs no instance of its
// own: the stable route leads to its instance, it is proven through it, and no twin is
// written (a twin under a shared root would defer the whole root).
func TestARevisionOnTheConfirmedWorkloadRootGetsNoTwin(t *testing.T) {
	r := twinRouters(1, nil)
	f := withPreview(componentFor(t, true, releaseapply.RouterProver{Routers: r}))
	ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
	f.passes(t)
	f.rollOut(t, true)
	f.untilRevision(t, 1, ready)
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	f.deliver(t, 2, withRoutesContent(t, componentSnapshot(t, ns, true)))
	f.untilRevision(t, 2, ready)
	rec := f.record(t)
	if rec.Snapshots[2]["app-workload"] != rec.Snapshots[1]["app-workload"] {
		t.Fatalf("record snapshots %v, want revision 2 on revision 1's workload root", rec.Snapshots)
	}
	if _, twins := stableAndTwins(t, ns); len(twins) != 0 {
		t.Fatalf("%d preview twins for a revision on the confirmed workload root, want none", len(twins))
	}
	for _, q := range r.questionsSoFar() {
		if q.Instance != "" || q.Port != "" {
			t.Fatalf("the routers were asked %+v, want only the stable route", q)
		}
	}
}

// Once the candidate is confirmed the stable route leads to its instance: the twin is no
// longer derived, and the component is proven through the stable route again, with that
// route's digest, so it is not Ready until the routers serve the stable route from it.
func TestAConfirmedCandidateIsProvenThroughTheStableRouteAgain(t *testing.T) {
	candidate := "app-workload-r2"
	id := celldelivery.InstanceID(candidate)
	r := twinRouters(1, map[string]int64{id: 2})
	f := withPreview(componentFor(t, true, releaseapply.RouterProver{Routers: r}))
	ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
	f.passes(t)
	f.rollOut(t, true)
	f.untilRevision(t, 1, ready)
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	f.deliver(t, 2, withImage(t, componentSnapshot(t, ns, true), "registry.example/app@sha256:"+strings.Repeat("b", 64), false))
	f.untilRevision(t, 2, func(loopruntimev1.ComponentStatus) bool { return true })
	dep, svc := instanceOf(t, ns, candidate)
	f.rollOutInstance(t, dep, svc, "h2", "10.0.0.2")
	f.untilRevision(t, 2, ready)
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	// The routers still serve revision 1 through the stable route: the component's proof was
	// bound to the twin's digest, and the stable route's is another.
	r.mu.Lock()
	r.asked = nil
	r.mu.Unlock()
	comp := f.untilRevision(t, 2, func(c loopruntimev1.ComponentStatus) bool { return c.Reason == string(health.ReasonRouteNotProven) })
	stable, _ := stableAndTwins(t, ns)
	for _, s := range stable {
		if got := backendOf(t, s); got != svc.Name {
			t.Fatalf("stable IngressRoute %s leads to %s once revision 2 is confirmed, want %s", s.GetName(), got, svc.Name)
		}
	}
	for _, q := range r.questionsSoFar() {
		if q.Instance != "" || q.Port != "" {
			t.Fatalf("the routers were asked %+v once revision 2 is confirmed, want the stable route alone (component %+v)", q, comp)
		}
	}
	// The routers serve the stable route from revision 2's instance: Ready again.
	r.mu.Lock()
	r.answer = twinRouters(2, nil).answer
	r.mu.Unlock()
	f.untilRevision(t, 2, ready)
}

// A twin is asked for the revision its instance was created for, which the record holds for
// the root it runs under, not the candidate's: a revision that takes back an instance of an
// earlier one (A to B to A) is answered with that earlier revision.
func TestATwinIsAskedForTheRevisionOfItsInstance(t *testing.T) {
	const ns = "ns"
	snap, err := celldelivery.ParseSnapshot(componentSnapshot(t, ns, true))
	if err != nil {
		t.Fatal(err)
	}
	p := celldelivery.Placement{
		Roots:     map[string]string{"app": "app-r3", "app-workload": "app-workload-r1", "app-routes": "app-routes-r1"},
		Serving:   map[string]string{"app-workload": "app-workload-r2"},
		Revisions: map[string]int64{"app-workload-r1": 1, "app-workload-r2": 2},
	}
	objects, err := celldelivery.Rewrite(snap, p)
	if err != nil {
		t.Fatal(err)
	}
	twins, err := celldelivery.PreviewTwins(snap, p, celldelivery.PreviewOptions{RouterNamespace: routerNamespace, TLSOption: previewTLSOption})
	if err != nil || len(twins) != 1 {
		t.Fatalf("twins %v, %v; want one", twins, err)
	}
	rec := roots.Record{Roots: map[string]roots.Root{
		"app-workload-r1": {Revision: 1}, "app-workload-r2": {Revision: 2},
	}}
	served, err := releaseapply.PreviewRoutes(ns, snap, append(objects, twins...), p, rec, previewPort)
	want := routes.Served{Namespace: ns, Hosts: []string{appHost}, Revision: 1, Port: previewPort, Instance: celldelivery.InstanceID("app-workload-r1")}
	if err != nil || len(served) != 1 || !slices.Equal(served[0].Hosts, want.Hosts) || served[0].Revision != want.Revision ||
		served[0].Port != want.Port || served[0].Instance != want.Instance || served[0].Namespace != ns {
		t.Fatalf("preview routes %+v, %v; want %+v", served, err, want)
	}
}

// A twin that leads to an instance other than the one its header names proves nothing: an
// answer through it would be another instance's.
func TestATwinOfAnotherInstanceIsNotProvable(t *testing.T) {
	const ns = "ns"
	snap, err := celldelivery.ParseSnapshot(componentSnapshot(t, ns, true))
	if err != nil {
		t.Fatal(err)
	}
	p := celldelivery.Placement{
		Roots:     map[string]string{"app": "app-r2", "app-workload": "app-workload-r2", "app-routes": "app-routes-r1"},
		Serving:   map[string]string{"app-workload": "app-workload-r1"},
		Revisions: map[string]int64{"app-workload-r1": 1, "app-workload-r2": 2},
	}
	objects, err := celldelivery.Rewrite(snap, p)
	if err != nil {
		t.Fatal(err)
	}
	twins, err := celldelivery.PreviewTwins(snap, p, celldelivery.PreviewOptions{RouterNamespace: routerNamespace, TLSOption: previewTLSOption})
	if err != nil || len(twins) != 1 {
		t.Fatalf("twins %v, %v; want one", twins, err)
	}
	rec := roots.Record{Roots: map[string]roots.Root{"app-workload-r1": {Revision: 1}, "app-workload-r2": {Revision: 2}}}
	for name, mutate := range map[string]func(route map[string]any){
		"the header of another instance": func(route map[string]any) {
			route["match"] = fmt.Sprintf("Host(`%s`) && Header(`%s`, `%s`)", appHost, celldelivery.InstanceHeader, celldelivery.InstanceID("app-workload-r1"))
		},
		"the Service of another instance": func(route map[string]any) {
			route["services"] = []any{map[string]any{"name": celldelivery.InstanceName("app", "app-workload-r1"), "port": int64(80)}}
		},
		"no header": func(route map[string]any) { route["match"] = fmt.Sprintf("Host(`%s`)", appHost) },
	} {
		t.Run(name, func(t *testing.T) {
			twin := celldelivery.SnapshotObject{Root: twins[0].Root, Manifest: deepCopy(twins[0].Manifest)}
			list, _, _ := unstructured.NestedSlice(twin.Manifest, "spec", "routes")
			mutate(list[0].(map[string]any))
			if err := unstructured.SetNestedSlice(twin.Manifest, list, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
			served, err := releaseapply.PreviewRoutes(ns, snap, append(slices.Clone(objects), twin), p, rec, previewPort)
			if !errors.Is(err, releaseapply.ErrRouteNotProvable) {
				t.Fatalf("preview routes %+v, %v; want ErrRouteNotProvable", served, err)
			}
		})
	}
}

// withRoutesContent is snapshot with the routes root's content changed alone: the next
// revision keeps the workload root, and has a routes root of its own.
func withRoutesContent(t *testing.T, snapshot []byte) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range snap.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitRoutes {
			snap.Roots[i].Content = strings.Repeat("f", 64)
		}
	}
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func firstRoute(t *testing.T, o unstructured.Unstructured) map[string]any {
	t.Helper()
	list, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
	if len(list) == 0 {
		t.Fatalf("IngressRoute %s has no route", o.GetName())
	}
	return list[0].(map[string]any)
}

func backendOf(t *testing.T, o unstructured.Unstructured) string {
	t.Helper()
	services, _, _ := unstructured.NestedSlice(firstRoute(t, o), "services")
	if len(services) == 0 {
		t.Fatalf("IngressRoute %s has no service", o.GetName())
	}
	name, _ := services[0].(map[string]any)["name"].(string)
	return name
}

func deepCopy(m map[string]any) map[string]any {
	return (&unstructured.Unstructured{Object: m}).DeepCopy().Object
}

func (r *routers) questionsSoFar() []routes.Served {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.asked)
}

// boundProver is a route prover that keeps, per revision, the names of the routes of the
// last component it was asked to prove, the routes whose digest the proof is bound to.
type boundProver struct {
	inner  releaseapply.RouteProver
	mu     sync.Mutex
	routes map[int64][]string
}

func (p *boundProver) Prove(ctx context.Context, c releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
	names := []string{}
	for _, o := range c.Routes {
		names = append(names, o.GetName())
	}
	p.mu.Lock()
	if p.routes == nil {
		p.routes = map[int64][]string{}
	}
	p.routes[exp.Release.Revision] = names
	p.mu.Unlock()
	return p.inner.Prove(ctx, c, exp)
}

func (p *boundProver) routesOf(revision int64) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.routes[revision]
}
