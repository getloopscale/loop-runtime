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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
}

// errNotWritten marks the steps this first commit leaves out, so the kind test fails red.
var errNotWritten = errors.New("scaletozero: not written yet")

// Enter takes one step of the way into HTTP at zero and reports whether the app is there.
func (m Mode) Enter(ctx context.Context, app App) (bool, error) { return false, errNotWritten }

// Leave takes one step of the way out of HTTP at zero, to bounds, and reports whether the app
// is there.
func (m Mode) Leave(ctx context.Context, app App, to Bounds) (bool, error) {
	return false, errNotWritten
}
