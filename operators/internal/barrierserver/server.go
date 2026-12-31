// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package barrierserver is a cell's server of the admission webhooks that keep an
// environment's writes on record (#1296): the barrier's fence (barrier.Handler), the cleanup
// admission (barrier.CleanupAdmission), the namespace exclusion (exclusion.Admission) and the
// scale guard (scalebounds.Admission). It
// builds the handlers and the registrations from one Config, so what the cell registers and
// what the server answers cannot drift apart.
package barrierserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// The paths the server answers on, one per handler.
const (
	BarrierPath    = "/barrier"
	CleanupPath    = "/cleanup"
	ExclusionPath  = "/exclusive"
	ScaleGuardPath = "/scale-guard"
)

// The ValidatingWebhookConfigurations a cell registers, one per handler.
const (
	BarrierConfiguration    = "loop-runtime-barrier"
	CleanupConfiguration    = "loop-runtime-barrier-cleanup"
	ExclusionConfiguration  = "loop-runtime-namespace-exclusion"
	ScaleGuardConfiguration = "loop-runtime-scale-guard"
)

// ServiceName is the Service a cell serves the four handlers behind, in its platform
// namespace, on ServicePort (the chart's templates/cell-barrier.yaml).
const (
	ServiceName = "loop-runtime-barrier"
	ServicePort = int32(443)
)

// ServiceClient is the client configuration of a handler of the cell's server at path: its
// Service in namespace, as the chart registers every handler.
func ServiceClient(namespace, path string) admissionregistrationv1.WebhookClientConfig {
	port := ServicePort
	return admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{
		Namespace: namespace, Name: ServiceName, Path: &path, Port: &port}}
}

// ScaleGuard is the registration of the scale guard a cell holds, and the webhooks it must
// hold, for a server behind its Service in namespace: what scalebounds.Chain checks is
// installed before it certifies a pause or a floor.
func ScaleGuard(namespace string) (string, []admissionregistrationv1.ValidatingWebhook) {
	return ScaleGuardConfiguration, scalebounds.Webhooks(ServiceClient(namespace, ScaleGuardPath))
}

// Config is who writes in a cell, and where the barrier keeps its records.
type Config struct {
	// Operator is the username of the cell operator: the barrier fences its writes.
	Operator string
	// Controllers are the usernames of the controllers that write in the environments'
	// namespaces on their behalf (cert-manager, External Secrets): both the barrier and the
	// exclusion take them for fenced writers.
	Controllers []string
	// SystemCreators create objects with no owner in every new namespace
	// (barrier.SystemCreators): the barrier puts their CREATEs in an environment's namespace
	// on record.
	SystemCreators []string
	// ExclusionSystem are the control plane users the exclusion lets create in an
	// environment's namespace (exclusion.Admission.System).
	ExclusionSystem []string
	// Namespace is the platform namespace: the barrier keeps its records there, and its
	// server runs there. It is exempt from the cleanup admission and from the system creators'
	// registration (barrier.ExemptNamespaces).
	Namespace string
	// StartupNamespaces are the namespaces of what the server needs to start or to renew its
	// key pair (cert-manager): they are exempt too, so a barrier down cannot keep cert-manager
	// from bringing its pods back, and cert-manager from bringing the barrier back.
	StartupNamespaces []string
}

// Exempt is the one list of namespaces the registrations and the records leave out.
func (c Config) Exempt() []string {
	return barrier.ExemptNamespaces(c.Namespace, c.StartupNamespaces...)
}

// exclusionSystem is ExclusionSystem with every system creator: the barrier puts their CREATEs
// in an environment's namespace on record, so the exclusion lets them create there too.
func (c Config) exclusionSystem() []string {
	out := slices.Clone(c.ExclusionSystem)
	for _, u := range c.SystemCreators {
		if !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

func (c Config) validate() error {
	if c.Operator == "" || c.Namespace == "" {
		return errors.New("barrierserver: the configuration needs the operator's username and the platform namespace")
	}
	if slices.Contains(c.Controllers, c.Operator) {
		return fmt.Errorf("barrierserver: %s is listed as the operator and as a controller", c.Operator)
	}
	return nil
}

// Handler serves the four handlers on their paths. live must read from the API server, never
// from a cache: the cleanup admission decides a write on the namespace as it is now, and a
// cache can still hold a namespace of the same name gone before (#1298, #1322); the barrier
// tells an environment's namespace on the same read, and the scale guard reads a pause the
// operator set a moment before.
func Handler(cfg Config, live client.Client) (http.Handler, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if live == nil {
		return nil, errors.New("barrierserver: the handlers need a client of the API server")
	}
	exempt := cfg.Exempt()
	fence, err := barrier.Handler(barrier.WebhookConfig{
		Writer:      cfg.Operator,
		Controllers: cfg.Controllers,
		System:      cfg.SystemCreators,
		Record:      &barrier.Store{Client: live, Namespace: cfg.Namespace, Exempt: exempt, Admissible: roots.Admissible},
		Evidence:    &barrier.Store{Client: live, Namespace: cfg.Namespace, Exempt: exempt},
		Namespaces:  live,
		Environment: EnvironmentOf(live),
		References:  routes.References,
	})
	if err != nil {
		return nil, err
	}
	cleanup, err := barrier.CleanupAdmission{
		Operator:   cfg.Operator,
		Record:     &barrier.Store{Client: live, Namespace: cfg.Namespace, Exempt: exempt},
		Namespaces: live,
	}.Handler()
	if err != nil {
		return nil, err
	}
	exclusive, err := exclusion.Admission{Operator: cfg.Operator, System: cfg.exclusionSystem(), Controllers: cfg.Controllers}.Handler()
	if err != nil {
		return nil, err
	}
	guard, err := scalebounds.Admission{Reader: live}.Handler()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("POST "+BarrierPath, fence)
	mux.Handle("POST "+CleanupPath, cleanup)
	mux.Handle("POST "+ExclusionPath, exclusive)
	mux.Handle("POST "+ScaleGuardPath, guard)
	return mux, nil
}

// EnvironmentOf maps a namespace to the environment its EnvironmentLabel names, reading the
// namespace from reader. A namespace that cannot be read is an error, and the barrier refuses
// the write.
func EnvironmentOf(reader client.Reader) func(ctx context.Context, namespace string) (string, bool, error) {
	return func(ctx context.Context, namespace string) (string, bool, error) {
		ns := &corev1.Namespace{}
		if err := reader.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
			return "", false, fmt.Errorf("read namespace %s: %w", namespace, err)
		}
		env, ok := ns.Labels[barrier.EnvironmentLabel]
		return env, ok && env != "", nil
	}
}

// Registrations are the ValidatingWebhookConfigurations of the four handlers, each at
// clientFor of its path. A cell's chart renders the same (TestChartRegistersWhatTheServerAnswers).
func Registrations(cfg Config, clientFor func(path string) admissionregistrationv1.WebhookClientConfig) ([]admissionregistrationv1.ValidatingWebhookConfiguration, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	exempt := cfg.Exempt()
	fence := barrier.Webhooks(clientFor(BarrierPath), []string{cfg.Operator}, cfg.Namespace)
	if len(cfg.Controllers) > 0 {
		fence = append(fence, barrier.ControllerWebhook(clientFor(BarrierPath), cfg.Controllers))
	}
	if len(cfg.SystemCreators) > 0 {
		fence = append(fence, barrier.SystemWebhook(clientFor(BarrierPath), cfg.SystemCreators, exempt))
	}
	configuration := func(name string, hooks []admissionregistrationv1.ValidatingWebhook) admissionregistrationv1.ValidatingWebhookConfiguration {
		return admissionregistrationv1.ValidatingWebhookConfiguration{
			TypeMeta:   metav1.TypeMeta{APIVersion: admissionregistrationv1.SchemeGroupVersion.String(), Kind: "ValidatingWebhookConfiguration"},
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Webhooks:   hooks,
		}
	}
	return []admissionregistrationv1.ValidatingWebhookConfiguration{
		configuration(BarrierConfiguration, fence),
		configuration(CleanupConfiguration, barrier.CleanupWebhooks(clientFor(CleanupPath), cfg.Operator, exempt)),
		configuration(ExclusionConfiguration, exclusion.Webhooks(clientFor(ExclusionPath))),
		configuration(ScaleGuardConfiguration, scalebounds.Webhooks(clientFor(ScaleGuardPath))),
	}, nil
}

// NewLiveClient is the server's client of the API server: every read is a request to it, with
// no informer behind (client.New starts none). Handler needs one.
func NewLiveClient(cfg *rest.Config) (client.Client, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register client-go scheme: %w", err)
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register loop-runtime scheme: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create the API server client: %w", err)
	}
	return c, nil
}
