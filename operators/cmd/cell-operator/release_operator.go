// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
	"github.com/getloopscale/loop-runtime/operators/internal/cellretirement"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// ControllerReleaseOperator applies each EnvironmentRelease of the cell through the barrier
// (releaseapply), as the operator's ServiceAccount, which the barrier fences.
const ControllerReleaseOperator = "release-operator"

// ReleaseOperatorLeaseName is the release operator's leader election Lease, in the platform
// namespace. The Lease only says which replica tries to lead: what the barrier admits is
// decided by the leader generation that replica raises after it acquires the Lease.
const ReleaseOperatorLeaseName = "release-operator.runtime.getloopscale.com"

// releaseOperatorEvents is the name the release operator's events are reported under.
const releaseOperatorEvents = "loop-runtime-release-operator"

func runReleaseOperator(ctx context.Context, cfg config, restCfg *rest.Config, scheme *runtime.Scheme) error {
	mgr, err := ctrl.NewManager(restCfg, releaseOperatorOptions(cfg, scheme))
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if err := addReleaseOperator(mgr, cfg, restCfg, ctrl.Log.WithName("release-operator"), nil); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}
	ctrl.Log.WithName("setup").Info("starting cell-operator", "controller", cfg.controller, "platformNamespace", cfg.platformNamespace)
	return mgr.Start(ctx)
}

func releaseOperatorOptions(cfg config, scheme *runtime.Scheme) ctrl.Options {
	return ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: cfg.metricsAddr},
		HealthProbeBindAddress:  cfg.healthProbeAddr,
		LeaderElection:          true,
		LeaderElectionID:        ReleaseOperatorLeaseName,
		LeaderElectionNamespace: cfg.platformNamespace,
		// A replica that loses the Lease stops its manager and the process exits, so its
		// generation is never used again: the next acquisition raises a new one.
		LeaderElectionReleaseOnCancel: true,
	}
}

// addReleaseOperator adds to mgr the runnable that, once this replica leads, raises the leader
// generation and only then registers the release reconciler under it. started, when set, is
// called with the reconciler's applier once it is registered.
func addReleaseOperator(mgr ctrl.Manager, cfg config, restCfg *rest.Config, log logr.Logger, started func(*releaseapply.Applier)) error {
	// Every write of the operator goes through one config, through the effect log and with
	// the audit IDs the barrier resolves attempts by.
	writes := rest.CopyConfig(restCfg)
	if err := releaseapply.RecordEffects(writes, releaseapply.EffectLogFunc(func(e releaseapply.Effect) {
		log.V(1).Info("effect", "verb", e.Verb, "resource", e.Resource.String(), "subresource", e.Subresource,
			"namespace", e.Namespace, "name", e.Name, "auditID", e.AuditID, "code", e.Code, "outcome", e.Outcome)
	})); err != nil {
		return err
	}
	barrier.SendAuditIDs(writes)
	if cfg.requestTimeout > 0 {
		writes.Timeout = cfg.requestTimeout
	}
	c, err := client.New(writes, client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return fmt.Errorf("create the release operator's client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(writes)
	if err != nil {
		return fmt.Errorf("create the release operator's dynamic client: %w", err)
	}
	// The dependents of a root being retired, and the kinds an environment's retirement lists,
	// are read through discovery, so a kind the record names but the cell no longer serves
	// fails the deletion instead of passing it.
	disc, err := discovery.NewDiscoveryClientForConfig(writes)
	if err != nil {
		return fmt.Errorf("create the release operator's discovery client: %w", err)
	}
	operator, err := operatorSubject(cfg.operator)
	if err != nil {
		return err
	}
	// The route probe reads and forwards outside the barrier: it writes nothing an
	// environment holds.
	// Each request of its client is bounded like the writes; the port forwards are bounded by
	// the probe itself, and a client timeout would cut their streams.
	probeCfg := rest.CopyConfig(restCfg)
	probeCfg.Timeout = cfg.requestTimeout
	kube, err := kubernetes.NewForConfig(probeCfg)
	if err != nil {
		return fmt.Errorf("create the route probe's client: %w", err)
	}
	prober := releaseapply.RouterProver{Routers: routes.Prober{Kube: kube, Namespace: cfg.routerNamespace, Selector: cfg.routerSelector,
		Config: restCfg, Port: cfg.routerPort, Consecutive: cfg.routeProbeAnswers}}
	return mgr.Add(&releaseLeader{mgr: mgr, client: c, dynamic: dyn, discovery: disc, namespace: cfg.platformNamespace,
		exempt: barrier.ExemptNamespaces(cfg.platformNamespace, cfg.startupNS...), log: log, started: started, routes: prober, operator: operator,
		dependents:  &barrier.Verifier{Client: c, Discovery: disc, Dynamic: dyn},
		previewPort: cfg.routerPreviewPort, previewTLSOption: cfg.routerPreviewTLSOption, routerNamespace: cfg.routerNamespace})
}

// releaseLeader runs on the replica that holds the Lease. It raises the leader generation
// before anything else, so the release effects send every write under a generation no
// earlier leader had, and registers the reconciler with it. A raise that fails or that
// another acquisition took (barrier.ErrGenerationTaken) stops the manager: the process
// exits and the next acquisition raises again.
type releaseLeader struct {
	mgr       ctrl.Manager
	client    client.Client
	dynamic   dynamic.Interface
	discovery discovery.DiscoveryInterface
	namespace string
	// operator is the subject the holds of the environments' namespaces bind.
	operator rbacv1.Subject
	// exempt is the barrier server's list (barrierserver, --startup-namespaces): no record
	// opens for a namespace the cleanup admission is not sent CREATEs in.
	exempt []string
	log    logr.Logger
	// started, when set, is called with the applier once the reconciler is registered.
	started func(*releaseapply.Applier)
	// routes proves the route of a server (B27), and its routers tell the retirement of the
	// unused roots when they serve the confirmed revision's routes.
	routes releaseapply.RouterProver
	// dependents lists the dependents of a root being retired.
	dependents roots.Dependents
	// previewPort, previewTLSOption and routerNamespace are the routers' preview entry point,
	// the TLSOption a candidate's twin names and their namespace (#1967).
	previewPort, previewTLSOption, routerNamespace string
}

var _ manager.LeaderElectionRunnable = (*releaseLeader)(nil)

func (l *releaseLeader) NeedLeaderElection() bool { return true }

func (l *releaseLeader) Start(ctx context.Context) error {
	generation, err := barrier.Generations{Client: l.client, Namespace: l.namespace}.Next(ctx)
	if err != nil {
		return fmt.Errorf("raise the leader generation: %w", err)
	}
	l.log.Info("leading", "generation", generation)
	writes := &barrier.Store{Client: l.client, Namespace: l.namespace, Exempt: l.exempt}
	applier := &releaseapply.Applier{
		Client: l.client, Dynamic: l.dynamic, Reader: l.mgr.GetAPIReader(),
		Writes: writes, Roots: &roots.Store{Writes: writes}, Generation: generation, Routes: l.routes, Operator: l.operator,
		RouteConvergence: l.routes.Routers, Dependents: l.dependents,
		Events:      l.mgr.GetEventRecorder(releaseOperatorEvents),
		PreviewPort: l.previewPort, PreviewTLSOption: l.previewTLSOption, RouterNamespace: l.routerNamespace,
		Scale: scaleCertifier(l.mgr.GetAPIReader(), l.namespace),
	}
	r, err := releaseapply.New(releaseapply.Reconciler{
		Client: l.client, Reader: l.mgr.GetAPIReader(), Effects: applier, Events: applier.Events,
	})
	if err != nil {
		return err
	}
	if err := r.SetupWithManager(l.mgr); err != nil {
		return fmt.Errorf("register the release reconciler: %w", err)
	}
	if err := l.addRetirement(applier); err != nil {
		return err
	}
	if l.started != nil {
		l.started(applier)
	}
	<-ctx.Done()
	return nil
}

// scaleCertifier certifies the pause and the floor of the workloads of the cell through the
// scale guard the cell's barrier server answers for, registered as the chart registers it
// (TestTheReleaseOperatorCertifiesThroughTheChartsScaleGuard).
func scaleCertifier(reader client.Reader, namespace string) releaseapply.ChainCertifier {
	registration, guard := barrierserver.ScaleGuard(namespace)
	return releaseapply.ChainCertifier{Reader: reader, Registration: registration, Guard: guard}
}

// addRetirement runs the cell's retirement of the environments core deleted under the
// generation the reconciler writes with (package cellretirement): a second generation would
// fence one of the two. Its holds bind the inventory to the operator the applier names.
func (l *releaseLeader) addRetirement(applier *releaseapply.Applier) error {
	return l.mgr.Add(&cellretirement.Loop{
		Reader: l.mgr.GetAPIReader(), Namespace: l.namespace, Log: l.log.WithName("retirement"),
		Retirer: &cellretirement.Retirer{
			Client: l.client, Dynamic: l.dynamic, Writes: applier.Writes, Generation: applier.Generation, Operator: applier.Operator,
			Verifier: &barrier.Verifier{Client: l.client, Discovery: l.discovery, Dynamic: l.dynamic},
		},
	})
}
