// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pausing pauses a server at zero replicas behind the paused page, and resumes it.
//
// A paused app's route leads to the paused responder (operators/internal/pausedpage) through
// the ExternalName Service of the app's namespace that names it, never to the app's Service or
// to the HTTP add-on's interceptor: a request held by the interceptor would wait for a wake the
// pause refuses, and the app's Service has no endpoint to answer it.
package pausing

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/ingressroute"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// ErrNotYet: a condition of the next step does not hold yet; the caller steps again later.
var ErrNotYet = errors.New("pausing: the next step waits")

// App names the objects of one server in Namespace.
type App struct {
	Namespace string
	// Name is the Deployment's, and its Service's.
	Name string
	// IngressRoute is the app's route, on EntryPoint.
	IngressRoute string
	EntryPoint   string
	// Paused is the Service of Namespace that leads to the paused responder, and Interceptor
	// the one that leads to the HTTP add-on's interceptor.
	Paused, Interceptor string
}

// Mode drives pauses and resumes.
type Mode struct {
	Writer  *barrier.Writer
	Reader  client.Reader
	Chain   scalebounds.Chain
	Routers ingressroute.Routers
	// PausedProbe returns nil when the paused responder answers with the paused page.
	PausedProbe func(ctx context.Context) error
	// InterceptorProbe sends a request through the interceptor with the app's route header
	// and returns nil when the app answers it.
	InterceptorProbe func(ctx context.Context, app App) error
}

// Pause takes one step of the way to the pause and reports whether the app is paused. Every
// call reads the objects again, so an interrupted pause resumes where it stopped:
//  1. once the paused responder answers, move the route to it;
//  2. wait until every router serves it, so no request reaches the app's Service or the
//     interceptor from then on;
//  3. pause the ScaledObject at zero;
//  4. certify the pause (scalebounds.Chain.CertifyPause): the Deployment is at zero and a
//     write of the autoscalers decided before the pause conflicts.
func (m Mode) Pause(ctx context.Context, app App) (bool, error) {
	ingress, err := ingressroute.Read(ctx, m.Reader, app.Namespace, app.IngressRoute)
	if err != nil {
		return false, fmt.Errorf("pausing: %w", err)
	}
	if !ingressroute.LeadsTo(ingress, app.Paused) {
		if err := m.PausedProbe(ctx); err != nil {
			return false, fmt.Errorf("%w: the paused responder does not answer yet: %v", ErrNotYet, err)
		}
		return false, ingressroute.RouteTo(ctx, m.Writer, ingress, app.Paused)
	}
	if err := ingressroute.Served(ctx, m.Routers, ingress, app.EntryPoint, app.Paused); err != nil {
		return false, fmt.Errorf("%w: %v", ErrNotYet, err)
	}
	if err := m.Chain.Pause(ctx, app.Namespace, app.Name); err != nil {
		return false, err
	}
	if err := m.Chain.CertifyPause(ctx, app.Namespace, app.Name); err != nil {
		return false, err
	}
	return true, nil
}

// Resume takes one step of the way out of the pause, to the route back (the app's Service, or
// the interceptor for an app at HTTP at zero), and reports whether the app is back:
//  1. end the pause of the ScaledObject; KEDA scales the Deployment to its minimum again;
//  2. before the route goes back to the app's Service, certify the floor
//     (scalebounds.Chain.CertifyFloor) and wait until that many replicas are available, so
//     the route lands on the capacity it had; before it goes back to the interceptor, prove
//     the interceptor routes the app;
//  3. move the route back and wait until every router serves it.
func (m Mode) Resume(ctx context.Context, app App, back string) (bool, error) {
	if back != app.Name && back != app.Interceptor {
		return false, fmt.Errorf("pausing: resume %s/%s to %q, which is neither its Service nor the interceptor", app.Namespace, app.Name, back)
	}
	if changed, err := m.unpause(ctx, app); changed || err != nil {
		return false, err
	}
	ingress, err := ingressroute.Read(ctx, m.Reader, app.Namespace, app.IngressRoute)
	if err != nil {
		return false, fmt.Errorf("pausing: %w", err)
	}
	if !ingressroute.LeadsTo(ingress, back) {
		if back == app.Name {
			floor, err := m.Chain.CertifyFloor(ctx, app.Namespace, app.Name)
			if err != nil {
				return false, err
			}
			if floor < 1 {
				return false, fmt.Errorf("pausing: resume %s/%s to its Service with a minimum of 0: an app at HTTP at zero resumes to the interceptor", app.Namespace, app.Name)
			}
			if err := m.available(ctx, app, floor); err != nil {
				return false, err
			}
		} else if err := m.InterceptorProbe(ctx, app); err != nil {
			return false, fmt.Errorf("%w: the interceptor does not route %s/%s yet: %v", ErrNotYet, app.Namespace, app.Name, err)
		}
		return false, ingressroute.RouteTo(ctx, m.Writer, ingress, back)
	}
	if err := ingressroute.Served(ctx, m.Routers, ingress, app.EntryPoint, back); err != nil {
		return false, fmt.Errorf("%w: %v", ErrNotYet, err)
	}
	return true, nil
}

// unpause removes the pause annotation of the app's canonical ScaledObject, conditional on the
// read, and reports whether it wrote.
func (m Mode) unpause(ctx context.Context, app App) (bool, error) {
	so, err := scalebounds.ScaledObjectOf(ctx, m.Reader, app.Namespace, app.Name)
	if err != nil {
		return false, fmt.Errorf("pausing: %w", err)
	}
	if so == nil {
		return false, fmt.Errorf("pausing: deployment %s/%s has no ScaledObject %s", app.Namespace, app.Name, scalebounds.ScaledObjectName(app.Name))
	}
	annotations := so.GetAnnotations()
	if _, paused := annotations[scalebounds.PausedReplicasAnnotation]; !paused {
		return false, nil
	}
	delete(annotations, scalebounds.PausedReplicasAnnotation)
	so.SetAnnotations(annotations)
	if _, err := m.Writer.Update(ctx, so); err != nil {
		return false, fmt.Errorf("pausing: resume ScaledObject %s/%s: %w", app.Namespace, so.GetName(), err)
	}
	return true, nil
}

// available waits until floor replicas of the app's Deployment are available.
func (m Mode) available(ctx context.Context, app App, floor int32) error {
	dep := &appsv1.Deployment{}
	if err := m.Reader.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.Name}, dep); err != nil {
		return fmt.Errorf("pausing: read deployment %s/%s: %w", app.Namespace, app.Name, err)
	}
	if dep.Status.ObservedGeneration < dep.Generation || dep.Status.AvailableReplicas < floor {
		return fmt.Errorf("%w: deployment %s/%s has %d of %d replicas available", ErrNotYet, app.Namespace, app.Name, dep.Status.AvailableReplicas, floor)
	}
	return nil
}
