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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// routers stands for the cell's routers: answer says whether they serve a route from the
// instance it leads to, and asked keeps every route they were asked about.
type routers struct {
	mu     sync.Mutex
	asked  []routes.Served
	answer func(routes.Served) error
}

func (r *routers) Serves(_ context.Context, route routes.Served) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, route)
	return r.answer(route)
}

// serving answers that the routers serve the route of host from the instance of revision,
// and only that route.
func serving(host string, revision int64) *routers {
	return &routers{answer: func(route routes.Served) error {
		if slices.Equal(route.Hosts, []string{host}) && route.Revision == revision {
			return nil
		}
		return fmt.Errorf("%w: answered from another instance", routes.ErrNotConverged)
	}}
}

// A server on its first deploy is Ready once the cell's routers serve its host from its own
// instance, the revision its revision Middleware names: the routers are asked about exactly
// that, and the release is Ready only with their answer.
func TestAServerIsReadyOnceTheRoutersServeItsHostFromItsInstance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		routers *routers
		ready   bool
		reason  string
	}{
		{name: "they serve it from the instance", routers: serving("app.apps.example.com", 1), ready: true},
		{name: "they serve it from another instance", routers: serving("app.apps.example.com", 2), reason: string(health.ReasonRouteNotProven)},
		{name: "they cannot be asked", routers: &routers{answer: func(routes.Served) error { return errors.New("the port forward broke") }},
			reason: releaseapply.ReasonHealthUnreadable},
		// The probe wraps every failure to list or reach the routers in ErrNotConverged, a
		// refusal of the API server too.
		{name: "the operator may not ask them", routers: &routers{answer: func(routes.Served) error {
			return fmt.Errorf("%w: the router pods cannot be listed: %w", routes.ErrNotConverged,
				apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no list in traefik")))
		}}, reason: releaseapply.ReasonHealthUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := componentFor(t, true, releaseapply.RouterProver{Routers: tc.routers})
			f.passes(t)
			f.rollOut(t, true)
			f.passes(t)
			cond, comp := f.ready(t)
			if got := cond != nil && cond.Status == metav1.ConditionTrue; got != tc.ready {
				t.Fatalf("Ready %+v (component %+v), want ready %v", cond, comp, tc.ready)
			}
			if !tc.ready && comp.Reason != tc.reason {
				t.Fatalf("component %+v, want reason %s", comp, tc.reason)
			}
			want := routes.Served{Namespace: f.release.Namespace, Hosts: []string{"app.apps.example.com"}, Revision: 1}
			if len(tc.routers.asked) == 0 || !slices.ContainsFunc(tc.routers.asked, func(r routes.Served) bool {
				return r.Namespace == want.Namespace && slices.Equal(r.Hosts, want.Hosts) && r.Revision == want.Revision
			}) {
				t.Fatalf("the routers were asked about %+v, want %+v", tc.routers.asked, want)
			}
		})
	}
}

// While the confirmed instance still serves the routes, an answer through them is the
// confirmed instance's: the candidate's route is not proven through them, and the routers are
// not asked.
func TestARouteThatLeadsToTheConfirmedInstanceProvesNothingOfTheCandidate(t *testing.T) {
	c := releaseapply.Component{Name: "app", Root: celldelivery.SnapshotRoot{Name: "app-workload", Unit: loopruntimev1.OwnershipUnitWorkload}}
	p := celldelivery.Placement{Roots: map[string]string{"app-workload": "app-workload-r2"}, Serving: map[string]string{"app-workload": "app-workload-r1"}}
	if err := c.Serve("ns", celldelivery.Snapshot{}, nil, p, roots.Record{}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if c.Served != nil || !strings.Contains(c.Unserved, "confirmed instance") {
		t.Fatalf("the candidate's routes: Served %+v, Unserved %q; want none, the confirmed instance serving", c.Served, c.Unserved)
	}
	r := &routers{answer: func(routes.Served) error { return nil }}
	_, err := releaseapply.RouterProver{Routers: r}.Prove(context.Background(), c, health.Expectation{})
	if !errors.Is(err, releaseapply.ErrRouteNotProven) || len(r.asked) != 0 {
		t.Fatalf("prove the candidate's route: %v after asking %d times; want ErrRouteNotProven, asking nobody", err, len(r.asked))
	}
}
