// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// interceptorServicePort is the port of the interceptor's Service, the one the renderer's
// routes to an app at zero name (InterceptorPort in api/internal/manifests/renderer_ingress.go).
const interceptorServicePort = 8080

// ErrPlatformServiceTaken: a Service under the name of a platform Service of the namespace is
// not one: another type or external name.
var ErrPlatformServiceTaken = errors.New("a Service holds the name of a platform Service and is not it")

// PlatformServices are the Services every App namespace of an environment holds outside its
// roots, the same in every environment: the ExternalName Services through which a route
// reaches the paused responder (cellapi.PausedServiceName) and the KEDA HTTP interceptor
// (cellapi.InterceptorServiceName). The cell's admission takes an ExternalName Service only
// under these names and to these hosts. No snapshot holds them (celldelivery.Rewrite), so no
// revision creates, changes or retires them: a pause, a resume or an app at zero changes only
// objects its revision already has, and no app's root takes a name two apps of the namespace
// would share. They go with the namespace.
func PlatformServices(namespace string, identity loopruntimev1.EnvironmentIdentity) []*corev1.Service {
	service := func(name, external string, port int32) *corev1.Service {
		return &corev1.Service{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{
				celldelivery.TenantIDLabel:       identity.TenantID,
				celldelivery.ProjectIDLabel:      identity.ProjectID,
				celldelivery.EnvironmentUIDLabel: identity.EnvironmentUID,
			}},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: external,
				Ports: []corev1.ServicePort{{Name: "http", Port: port, TargetPort: intstr.FromInt32(port), Protocol: corev1.ProtocolTCP}}},
		}
	}
	return []*corev1.Service{
		service(cellapi.PausedServiceName, cellapi.PausedExternalName, cellapi.PausedServicePort),
		service(cellapi.InterceptorServiceName, cellapi.InterceptorExternalName, interceptorServicePort),
	}
}

// platformServices creates the platform Services of the release's namespace that are not
// there, each a CREATE of the barrier, like the hold. A Service already under one of their
// names is kept when it is that platform Service: an ExternalName to its host, which is the
// only ExternalName the admission takes under the name. Any other is ErrPlatformServiceTaken.
func (a *Applier) platformServices(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease) error {
	env := Environment(release)
	for _, want := range PlatformServices(release.Namespace, release.Spec.Identity) {
		live := &corev1.Service{}
		err := a.Reader.Get(ctx, client.ObjectKeyFromObject(want), live)
		switch {
		case err == nil:
			if live.Spec.Type != corev1.ServiceTypeExternalName || live.Spec.ExternalName != want.Spec.ExternalName {
				return fmt.Errorf("%w: Service %s/%s is %s %q, want ExternalName %q", ErrPlatformServiceTaken,
					live.Namespace, live.Name, live.Spec.Type, live.Spec.ExternalName, want.Spec.ExternalName)
			}
			continue
		case !apierrors.IsNotFound(err):
			return fmt.Errorf("read Service %s/%s: %w", want.Namespace, want.Name, err)
		}
		_, err = w.Create(ctx, want)
		if rerr := a.resolve(ctx, env, err); rerr != nil {
			return rerr
		}
		// Created by a write whose answer was lost, or by a pass before: the next pass reads it.
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create Service %s/%s: %w", want.Namespace, want.Name, err)
		}
	}
	return nil
}
