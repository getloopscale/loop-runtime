// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// noEffects is the release reconciler's Effects for a test that must start none.
type noEffects struct{ t *testing.T }

func (e noEffects) Apply(context.Context, *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	e.t.Error("an effect started on a release the operator refuses")
	return reconcile.Result{}, nil
}

func (e noEffects) Settle(context.Context, *loopruntimev1.EnvironmentRelease) (reconcile.Result, bool, error) {
	e.t.Error("a settlement on a release the operator refuses")
	return reconcile.Result{}, false, nil
}

func (e noEffects) RecoverStatus(context.Context, *loopruntimev1.EnvironmentRelease) error {
	e.t.Error("a status recovery on a release the operator refuses")
	return nil
}

func (e noEffects) RecordStatus(context.Context, *loopruntimev1.EnvironmentRelease, loopruntimev1.EnvironmentReleaseStatus) error {
	e.t.Error("a status write on a release the operator refuses")
	return nil
}

// A release whose status a newer operator wrote is refused with a Warning event on the release
// (releaseapply.ReasonNewerStatusSchema). The event is the operator's own write, under its
// ServiceAccount and the RBAC the chart grants it, through the event recorder of a
// controller-runtime manager, as the cell operator records it: a denied write would leave the
// refusal invisible, since the recorder only logs its failures.
func TestOperatorReportsANewerStatusSchemaAsItsServiceAccount(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	ns := c.namespace(t, "refusal-event", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	r := release(ns.Name, "environment", tenantA, 1, 1)
	mustCreate(t, c.agent, r)
	// A newer operator's status: a schema above this build's, with fields this build knows.
	r.Status.SchemaVersion = loopruntimev1.EnvironmentReleaseStatusSchemaVersion + 1
	if err := c.admin.Status().Update(ctx, r); err != nil {
		t.Fatalf("write the status of a newer operator: %v", err)
	}

	cfg := rest.CopyConfig(c.cell.Config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: celltest.ServiceAccount(operatorSA),
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
	}
	mgr, err := manager.New(cfg, manager.Options{
		Scheme:                 c.cell.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(run) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the manager: %v", err)
		}
	})
	rec, err := releaseapply.New(releaseapply.Reconciler{
		Client: c.operator, Reader: c.operator, Effects: noEffects{t},
		Events: mgr.GetEventRecorder("loop-runtime-cell-operator"),
	})
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: ns.Name, Name: r.Name}
	refuse := func() {
		t.Helper()
		if _, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key}); !errors.Is(err, releaseapply.ErrNewerStatusSchema) {
			t.Fatalf("reconcile of a status of a newer schema: %v; want ErrNewerStatusSchema", err)
		}
	}

	// The first refusal creates the event.
	refuse()
	first := awaitRefusalEvent(t, c, ns.Name, func(e eventsv1.Event) bool { return true })
	if first.Type != corev1.EventTypeWarning || first.Regarding.UID != r.UID || first.Regarding.Kind != "EnvironmentRelease" {
		t.Fatalf("event %s: type %s regarding %s %s; want a Warning regarding EnvironmentRelease %s",
			first.Name, first.Type, first.Regarding.Kind, first.Regarding.UID, r.UID)
	}
	// The next one, with the controller retrying the release, patches it into a series: a
	// refusal that goes on stays one event that counts its repeats.
	refuse()
	awaitRefusalEvent(t, c, ns.Name, func(e eventsv1.Event) bool { return e.Name == first.Name && e.Series != nil && e.Series.Count >= 2 })
}

// awaitRefusalEvent waits for a NewerStatusSchema event in namespace that matches, and fails
// after 30s.
func awaitRefusalEvent(t *testing.T, c *cell, namespace string, match func(eventsv1.Event) bool) eventsv1.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// What the last listing held.
	var seen []eventsv1.Event
	for {
		// Each listing has a timeout of its own: under the poll's deadline, client-go's rate
		// limiter refuses a wait that would pass it, and the listing would fail with the
		// limiter's error before the deadline (#1708).
		listCtx, listCancel := context.WithTimeout(context.Background(), 10*time.Second)
		events := &eventsv1.EventList{}
		err := c.admin.List(listCtx, events, client.InNamespace(namespace))
		listCancel()
		if err != nil {
			t.Fatal(err)
		}
		seen = seen[:0]
		for _, e := range events.Items {
			if e.Reason != releaseapply.ReasonNewerStatusSchema {
				continue
			}
			if match(e) {
				return e
			}
			seen = append(seen, e)
		}
		if ctx.Err() != nil {
			t.Fatalf("no matching %s event in namespace %s within 30s (%d of that reason: %+v): the operator's ServiceAccount cannot record it",
				releaseapply.ReasonNewerStatusSchema, namespace, len(seen), seen)
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}
