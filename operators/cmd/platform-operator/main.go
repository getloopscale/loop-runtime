// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Group D: Platform infrastructure controllers.
// ClusterCredential + GitRepositoryBinding + PlatformBootstrap.
// Low frequency, no external provisioner clients.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/httpclient"
	"github.com/getloopscale/loop-runtime/operators/internal/operatorboot"
	"github.com/getloopscale/loop-runtime/operators/internal/platform"
	"github.com/getloopscale/loop-runtime/operators/internal/tracing"
	"github.com/getloopscale/loop-runtime/pkg/healthcheck"

	_ "github.com/getloopscale/loop-runtime/operators/internal/metrics"
)

var scheme = runtime.NewScheme()

func init() {
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(fmt.Sprintf("failed to register client-go scheme: %v", err))
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		panic(fmt.Sprintf("failed to register loop-runtime/v1 scheme: %v", err))
	}
}

func main() {
	// T8.1 of deep-review-remediation-plan (closes find_infra_001 HIGH).
	if healthcheck.MaybeRunAndExit("http://127.0.0.1:8081/healthz") {
		return
	}

	var metricsAddr string
	var healthProbeAddr string
	var enableLeaderElection bool

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&healthProbeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election for controller manager.")
	flag.Parse()

	opts := zap.Options{Development: false}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	tracingShutdown, tracingErr := tracing.Init(context.Background(), "loop-runtime-platform-operator")
	if tracingErr != nil {
		setupLog.Error(tracingErr, "tracing init failed — continuing without tracing")
	}
	defer func() { _ = tracingShutdown(context.Background()) }()

	// Audit gap M04 #23 (§6.F.1b): RegisterTraceExtractor + the package-level
	// FromContext consumer were removed; this call was write-only into a
	// registry no one read. ContextLogger via NewContextLogger is the
	// replacement per ADR-0034 if trace_id-in-slog is needed.

	if operatorboot.PprofEnabled() {
		operatorboot.StartPprofServer()
	}

	argoCDNamespace := os.Getenv("ARGOCD_NAMESPACE")
	if argoCDNamespace == "" {
		argoCDNamespace = constants.DefaultArgoCDNamespace
	}

	restoreCfg, err := databaseRestoreConfig(os.Getenv)
	if err != nil {
		setupLog.Error(err, "invalid database restore configuration")
		os.Exit(1)
	}
	cacheOpts, err := managerCacheOptions(argoCDNamespace, restoreCfg.Namespace)
	if err != nil {
		setupLog.Error(err, "invalid manager cache scoping")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: healthProbeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "loop-runtime-platform-operator.runtime.getloopscale.com",
		Cache:                  cacheOpts,
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	httpClient := httpclient.New()

	if err := platform.SetupClusterCredentialController(mgr, argoCDNamespace); err != nil {
		setupLog.Error(err, "unable to setup ClusterCredentialController")
		os.Exit(1)
	}

	if err := platform.SetupGitRepositoryBindingController(mgr, httpClient); err != nil {
		setupLog.Error(err, "unable to setup GitRepositoryBindingController")
		os.Exit(1)
	}

	if err := platform.SetupPlatformBootstrapController(mgr, httpClient); err != nil {
		setupLog.Error(err, "unable to setup PlatformBootstrapController")
		os.Exit(1)
	}

	if err := platform.SetupDatabaseRestoreController(mgr, restoreCfg); err != nil {
		setupLog.Error(err, "unable to setup DatabaseRestoreController")
		os.Exit(1)
	}

	if err := platform.SetupPostgresParameterGrantController(mgr, restoreCfg); err != nil {
		setupLog.Error(err, "unable to setup PostgresParameterGrantController")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting platform-operator", "leaderElection", enableLeaderElection)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// managerCacheOptions scopes the manager's informers.
//
// CHG-2026-04-30-INFRA-NORMALIZE / Phase 2 condition C16. Cache
// scoping per ADR-0018 v2 C9 + operator-split-invariants.md I-1.
// PlatformBootstrap, GitRepositoryBinding, ClusterCredential all
// live in `loop-runtime-system` only.
//
// Secrets are read and written in two namespaces, the ones the chart grants
// through namespaced Roles: loop-runtime-system (cell kubeconfigs, the Gitea admin
// Secret, platform-tokens, Git credentials) and the ArgoCD namespace (the
// cluster, repository and repo-creds Secrets the controllers write for
// ArgoCD, and its admin Secret). The Secret informer — which also feeds the
// ClusterCredential controller's Secret watch — watches those two only. A
// resource naming a Secret anywhere else fails the read loudly instead of
// reaching it.
//
// DatabaseRestores and the Jobs that run them live in the namespace of the customer
// database clusters, where the chart grants a Role; their informers watch it alone.
func managerCacheOptions(argoCDNamespace, databaseRestoreNamespace string) (cache.Options, error) {
	platformCRDNamespaces := map[string]cache.Config{
		constants.NamespacePlatformSystem: {},
	}
	restoreNamespaces := map[string]cache.Config{databaseRestoreNamespace: {}}
	secretScope, err := operatorboot.SecretCache(constants.NamespacePlatformSystem, argoCDNamespace)
	if err != nil {
		return cache.Options{}, err
	}
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&loopruntimev1.PlatformBootstrap{}:    {Namespaces: platformCRDNamespaces},
			&loopruntimev1.GitRepositoryBinding{}: {Namespaces: platformCRDNamespaces},
			&loopruntimev1.ClusterCredential{}:    {Namespaces: platformCRDNamespaces},
			&corev1.Secret{}:                      secretScope,
			&loopruntimev1.DatabaseRestore{}:      {Namespaces: restoreNamespaces},
			&batchv1.Job{}:                        {Namespaces: restoreNamespaces},
			// So do PostgresParameterGrants, whose Jobs run there too.
			&loopruntimev1.PostgresParameterGrant{}: {Namespaces: restoreNamespaces},
		},
	}, nil
}

// databaseRestoreConfig reads the environment the chart sets. Without
// DATABASE_RESTORE_IMAGE the restore controller stays off.
func databaseRestoreConfig(getenv func(string) string) (platform.DatabaseRestoreConfig, error) {
	cfg := platform.DatabaseRestoreConfig{
		Namespace: getenv("DATABASE_RESTORE_NAMESPACE"),
		Image:     getenv("DATABASE_RESTORE_IMAGE"),
		Timeout:   20 * time.Minute,
	}
	if cfg.Namespace == "" {
		cfg.Namespace = constants.NamespaceTenantDatabases
	}
	if raw := getenv("DATABASE_RESTORE_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return cfg, fmt.Errorf("DATABASE_RESTORE_TIMEOUT=%q is not a positive duration", raw)
		}
		cfg.Timeout = d
	}
	return cfg, nil
}
