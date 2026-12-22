// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

var servicesGVR = schema.GroupVersionResource{Version: "v1", Resource: "services"}

// drained is a route check that finds nothing routed.
func drained(context.Context, string, roots.Root) error { return nil }

// routed is a store with a route check and the barrier's admission checks of the roots.
func routed(check func(context.Context, string, roots.Root) error) *roots.Store {
	w := writes()
	w.Admissible = roots.Admissible
	return &roots.Store{Writes: w, Drained: check}
}

// serving opens an environment whose component web is a Service: srv-r1 of revision 1 is
// Retained, srv-r2 of revision 2 is current.
func serving(t *testing.T, prefix string) string {
	t.Helper()
	env := environment(t, prefix)
	ctx := context.Background()
	s := routed(drained)
	for _, rev := range []int64{1, 2} {
		snapshot, fresh, err := s.Prepare(ctx, env, 1, rev, []roots.Component{{Name: "srv", Content: string(rune('a' + rev)), GVR: servicesGVR}})
		if err != nil {
			t.Fatal(err)
		}
		for _, root := range fresh {
			svc := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Service",
				"metadata": map[string]any{"name": root.Name},
				"spec":     map[string]any{"ports": []any{map[string]any{"name": "http", "port": int64(80)}}},
			}}
			created, err := dyn.Resource(servicesGVR).Namespace(env).Create(ctx, svc, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Ready(ctx, env, root.Name, created.GetUID()); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Confirm(ctx, env, 1, rev); err != nil {
			t.Fatal(err)
		}
		if snapshot["srv"] != "srv-r"+string(rune('0'+rev)) {
			t.Fatalf("revision %d made %v", rev, snapshot)
		}
	}
	return env
}

// route is the operator's write of a route of the environment that leads to refs.
func route(env, id string, refs ...barrier.ServiceRef) barrier.Attempt {
	return barrier.Attempt{ID: id, Writer: "loop-runtime-operator", Verb: barrier.VerbUpdate, Group: "traefik.io",
		Version: "v1alpha1", Resource: "ingressroutes", Namespace: env, Name: "app", Generation: 1, Routes: refs}
}

// A Service root still routed (a router replica installs it) is not retired: the store asks
// Drained, with the roots' namespace, and refuses the plan on its answer.
func TestRetirementWaitsUntilTheRootIsDrained(t *testing.T) {
	env := serving(t, "drained")
	ctx := context.Background()
	var asked []string
	still := errors.New("router pod traefik/traefik-b installs srv-r1")
	s := routed(func(_ context.Context, namespace string, root roots.Root) error {
		asked = append(asked, namespace+"/"+root.Name)
		return still
	})
	_, err := s.PlanRetire(ctx, env, 1, "srv-r1")
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), still.Error()) {
		t.Fatalf("srv-r1 was decided retirable while routed: %v", err)
	}
	if len(asked) != 1 || asked[0] != env+"/srv-r1" {
		t.Fatalf("Drained was asked %v, want %s/srv-r1 once", asked, env)
	}
	if _, err := routed(drained).PlanRetire(ctx, env, 1, "srv-r1"); err != nil {
		t.Fatalf("srv-r1 once drained: %v", err)
	}
}

// A store without a route check cannot tell that a Service root is drained: it refuses to
// retire one, and retires roots of other resources as before.
func TestServiceRootIsNotRetiredWithoutARouteCheck(t *testing.T) {
	env := serving(t, "unchecked")
	_, err := store().PlanRetire(context.Background(), env, 1, "srv-r1")
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), "no route check") {
		t.Fatalf("a Service root was decided retirable without a route check: %v", err)
	}
}

// A write admitted in the roots' namespace and not yet stored (an IngressRoute that still
// leads to srv-r1, say) may land after Drained read the routes: the store does not ask Drained
// until it ends.
func TestRetirementWaitsForThePendingWritesOfTheNamespace(t *testing.T) {
	env := serving(t, "routewrite")
	ctx := context.Background()
	s := routed(drained)
	if err := s.Writes.Admit(ctx, env, route(env, "route", barrier.ServiceRef{Namespace: env, Name: "srv-r1"})); err != nil {
		t.Fatal(err)
	}
	_, err := s.PlanRetire(ctx, env, 1, "srv-r1")
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), "write route") {
		t.Fatalf("srv-r1 was decided retirable with a write of its namespace pending: %v", err)
	}
}

// A route admitted after the retirement was planned changes the record: the commit is
// refused, and the route, admitted while srv-r1 was Retained, keeps it.
func TestRouteAdmittedAfterThePlanRefusesTheCommit(t *testing.T) {
	env := serving(t, "lateroute")
	ctx := context.Background()
	s := routed(drained)
	plan, err := s.PlanRetire(ctx, env, 1, "srv-r1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Writes.Admit(ctx, env, route(env, "rollback", barrier.ServiceRef{Namespace: env, Name: "srv-r1"})); err != nil {
		t.Fatalf("a route to the retained srv-r1: %v", err)
	}
	if err := s.CommitRetire(ctx, plan); !errors.Is(err, roots.ErrStaleDecision) {
		t.Fatalf("srv-r1 was retired with a route to it admitted after the plan: %v", err)
	}
	if st := state(t, env, "srv-r1"); st != roots.StateRetained {
		t.Fatalf("srv-r1 is %s, want Retained", st)
	}
}

// Once srv-r1 is retiring, a route to it is refused at admission, so none lands after the
// retirement was decided. A route may lead only to Services of its own namespace: one that
// leads elsewhere, or names another provider's service, cannot be checked against the roots
// of the namespace it reaches, and is refused.
func TestRouteToARootThatIsNotLiveIsRefused(t *testing.T) {
	env := serving(t, "liveroute")
	ctx := context.Background()
	s := routed(drained)
	retireWith(t, s, env, "srv-r1")
	for _, refused := range []struct {
		what string
		ref  barrier.ServiceRef
	}{
		{"the retiring srv-r1", barrier.ServiceRef{Namespace: env, Name: "srv-r1"}},
		{"a Service of another namespace", barrier.ServiceRef{Namespace: env + "-other", Name: "web"}},
		{"a TraefikService of another namespace", barrier.ServiceRef{Namespace: env + "-other", Name: "split", Provider: "TraefikService"}},
		{"a service of the Kubernetes provider by name", barrier.ServiceRef{Name: env + "-srv-r1-80", Provider: "kubernetescrd"}},
		{"another Service of the interceptor's namespace", barrier.ServiceRef{Namespace: "keda", Name: "keda-operator"}},
		{"a Service named as the interceptor in another namespace", barrier.ServiceRef{Namespace: env + "-other", Name: "keda-add-ons-http-interceptor-proxy"}},
	} {
		err := s.Writes.Admit(ctx, env, route(env, "to-"+strings.ReplaceAll(refused.what, " ", "-"), refused.ref))
		if !errors.Is(err, roots.ErrRouteNotLive) {
			t.Errorf("a route to %s was admitted: %v", refused.what, err)
		}
	}
	for _, admitted := range []barrier.ServiceRef{
		{Namespace: env, Name: "srv-r2"},
		{Namespace: env, Name: "split", Provider: "TraefikService"},
		{Name: "noop", Provider: "internal"},
		// The scale-to-zero interceptor, a platform Service that the renderer routes to
		// (api/internal/manifests/renderer_ingress.go); it is never a root.
		{Namespace: "keda", Name: "keda-add-ons-http-interceptor-proxy"},
	} {
		if err := s.Writes.Admit(ctx, env, route(env, "to-"+admitted.Name, admitted)); err != nil {
			t.Errorf("a route to %+v was refused: %v", admitted, err)
		}
	}
}

func retireWith(t *testing.T, s *roots.Store, env, name string) {
	t.Helper()
	ctx := context.Background()
	p, err := s.PlanRetire(ctx, env, 1, name)
	if err != nil {
		t.Fatalf("plan the retirement of %s: %v", name, err)
	}
	if err := s.CommitRetire(ctx, p); err != nil {
		t.Fatalf("commit the retirement of %s: %v", name, err)
	}
}
