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

// Pause takes one step of the way to the pause and reports whether the app is paused.
func (m Mode) Pause(ctx context.Context, app App) (bool, error) {
	return false, errors.New("pausing: not implemented")
}

// Resume takes one step of the way out of the pause, to the route back.
func (m Mode) Resume(ctx context.Context, app App, back string) (bool, error) {
	return false, errors.New("pausing: not implemented")
}
