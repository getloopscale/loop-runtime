// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// cell-operator runs in every cell. With --controller=delivery-agent it is the cell's
// delivery agent: it claims the cell's commands from the API's cell gateway over mutual
// TLS, as the cell its certificate names, and writes each revision as the environment's
// EnvironmentRelease under the agent's ServiceAccount. The cell operator that applies the
// releases is a second controller of this binary, run under its own ServiceAccount. With
// --controller=barrier-server it serves the cell's barrier webhooks (barrierserver). With
// --controller=paused-responder it answers the requests for paused apps (pausedpage).
package main

import (
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/operators/internal/runagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/healthcheck"
)

func main() {
	if healthcheck.MaybeRunAndExit("http://127.0.0.1:8081/healthz") {
		return
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: false})))
	setupLog := ctrl.Log.WithName("setup")

	cfg, err := loadConfig(os.Args[1:])
	if err != nil {
		setupLog.Error(err, "invalid configuration")
		os.Exit(1)
	}
	if err := run(cfg); err != nil {
		setupLog.Error(err, "cell-operator stopped", "controller", cfg.controller)
		os.Exit(1)
	}
}

func run(cfg config) error {
	if cfg.controller == ControllerBarrierServer {
		return runBarrierServer(ctrl.SetupSignalHandler(), cfg, ctrl.GetConfigOrDie())
	}
	if cfg.controller == ControllerRunGate {
		return runRunGate(ctrl.SetupSignalHandler(), cfg, ctrl.GetConfigOrDie())
	}
	if cfg.controller == ControllerPausedResponder {
		return runPausedResponder(ctrl.SetupSignalHandler(), cfg)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register client-go scheme: %w", err)
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register loop-runtime scheme: %w", err)
	}
	if cfg.controller == ControllerReleaseOperator {
		return runReleaseOperator(ctrl.SetupSignalHandler(), cfg, ctrl.GetConfigOrDie(), scheme)
	}

	// The credentials are read at the start, so a pod without them fails at once, and
	// again on every request after a change, so a rotation needs no restart.
	creds := &cellapi.FileCredentials{CertFile: cfg.certFile(), KeyFile: cfg.keyFile(), ServerCAFile: cfg.serverCAFile()}
	if err := creds.Load(); err != nil {
		return fmt.Errorf("load the cell's credentials from %s: %w", cfg.credentialsDir, err)
	}
	gateway, err := cellapi.NewClient(cellapi.ClientConfig{
		BaseURL: cfg.gatewayURL, Transport: creds, Timeout: cfg.requestTimeout, MaxClaimBytes: cfg.maxClaimBytes,
	})
	if err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), managerOptions(cfg, scheme))
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if _, _, err := addDelivery(mgr, cfg, gateway); err != nil {
		return err
	}
	if err := addRuns(mgr, cfg, gateway); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}
	ctrl.Log.WithName("setup").Info("starting cell-operator", "controller", cfg.controller, "cell", cfg.cellID,
		"gateway", cfg.gatewayURL, "platformNamespace", cfg.platformNamespace)
	return mgr.Start(ctrl.SetupSignalHandler())
}

// managerOptions is the manager of a cell's delivery agent: always elected, on one lease
// in the platform namespace.
func managerOptions(cfg config, scheme *runtime.Scheme) ctrl.Options {
	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.metricsAddr},
		HealthProbeBindAddress: cfg.healthProbeAddr,
		// Always elected. The claims do not rest on it: two agents of a cell take
		// different commands from the outbox, and the release's version precondition
		// fences two writes of one environment (#1136). The status reports do: only the
		// elected agent runs each step to the send (H2 in formal/delivery
		// StatusVersion.tla). A lost lease ends the manager, and with it the process.
		LeaderElection:                true,
		LeaderElectionID:              LeaseName,
		LeaderElectionNamespace:       cfg.platformNamespace,
		LeaderElectionReleaseOnCancel: true,
	}
}

// LeaseName is the lease the agents of a cell elect on.
const LeaseName = "delivery-agent.runtime.getloopscale.com"

// boundedClient reads and writes straight to the API server, with every request bounded by
// timeout: the reads, the writes and the discovery of their mapping, which runs outside
// the request's context. A request that never answers then costs one command one attempt,
// or one environment one report, not every one after it while the lease is still renewed
// (H2 in StatusVersion.tla, and the claim progress of DeliveryProgress.tla).
func boundedClient(restCfg *rest.Config, scheme *runtime.Scheme, timeout time.Duration) (client.Client, error) {
	bounded := rest.CopyConfig(restCfg)
	bounded.Timeout = timeout
	c, err := client.New(bounded, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create the delivery's API server client: %w", err)
	}
	return c, nil
}

// cellGateway is what the agent and the reporter ask of the cell gateway.
type cellGateway interface {
	deliveryagent.Gateway
	deliveryagent.StatusGateway
}

// addRuns adds the agent of workflow runs (operators/internal/runagent) under the same
// election as the delivery agent, with its own bounded client.
func addRuns(mgr ctrl.Manager, cfg config, gateway runagent.Gateway) error {
	kube, err := boundedClient(mgr.GetConfig(), mgr.GetScheme(), cfg.requestTimeout)
	if err != nil {
		return err
	}
	agent, err := runagent.New(runagent.Config{
		CellID:            cfg.cellID,
		PlatformNamespace: cfg.platformNamespace,
		Gateway:           gateway,
		Reader:            kube,
		Writer:            kube,
		Batch:             int32(cfg.batch),
		Interval:          cfg.pollInterval,
		Log:               ctrl.Log.WithName("run-agent"),
	})
	if err != nil {
		return err
	}
	if err := mgr.Add(agent); err != nil {
		return fmt.Errorf("add the run agent: %w", err)
	}
	return nil
}

// addDelivery adds the delivery agent and the status reporter to mgr, both under its
// election, and returns them.
func addDelivery(mgr ctrl.Manager, cfg config, gateway cellGateway) (*deliveryagent.Agent, *deliveryagent.Reporter, error) {
	// Reads go to the API server, never to an informer: the agent has no list or watch on
	// releases to feed one, and a read-back must see the write.
	kube, err := boundedClient(mgr.GetConfig(), mgr.GetScheme(), cfg.requestTimeout)
	if err != nil {
		return nil, nil, err
	}
	agent, err := deliveryagent.New(deliveryagent.Config{
		CellID:            cfg.cellID,
		PlatformNamespace: cfg.platformNamespace,
		Gateway:           gateway,
		Reader:            kube,
		Writer:            kube,
		Batch:             int32(cfg.batch),
		PollInterval:      cfg.pollInterval,
		MaxBackoff:        cfg.maxBackoff,
		ReplyAttempts:     cfg.replyAttempts,
		Log:               ctrl.Log.WithName("delivery-agent"),
	})
	if err != nil {
		return nil, nil, err
	}
	if err := mgr.Add(agent); err != nil {
		return nil, nil, fmt.Errorf("add the delivery agent: %w", err)
	}
	reporter, err := deliveryagent.NewReporter(deliveryagent.ReporterConfig{
		CellID:            cfg.cellID,
		PlatformNamespace: cfg.platformNamespace,
		Gateway:           gateway,
		Reader:            kube,
		Interval:          cfg.statusInterval,
		MaxBackoff:        max(cfg.maxBackoff, cfg.statusInterval),
		Log:               ctrl.Log.WithName("status-reporter"),
	})
	if err != nil {
		return nil, nil, err
	}
	if err := mgr.Add(reporter); err != nil {
		return nil, nil, fmt.Errorf("add the status reporter: %w", err)
	}
	return agent, reporter, nil
}
