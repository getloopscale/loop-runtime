// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// registry-token-minter runs on every cell, next to the sigstore policy-controller. It
// keeps in each tenant namespace a registry token that reads only that tenant's
// repositories, which the tenant image policy reads signatures with (#56).
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/getloopscale/loop-runtime/operators/internal/registrytoken"
	"github.com/getloopscale/loop-runtime/pkg/healthcheck"
)

func main() {
	if healthcheck.MaybeRunAndExit("http://127.0.0.1:8081/healthz") {
		return
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{Development: false})))
	setupLog := ctrl.Log.WithName("setup")

	cfg, err := loadConfig(os.Args[1:], os.Getenv)
	if err != nil {
		setupLog.Error(err, "invalid configuration")
		os.Exit(1)
	}
	if err := run(cfg); err != nil {
		setupLog.Error(err, "registry-token-minter stopped")
		os.Exit(1)
	}
}

func run(cfg config) error {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("register client-go scheme: %w", err)
	}

	// STS and ECR endpoints come from the SDK's own settings (AWS_ENDPOINT_URL and the
	// per-service variables), which is how the staging emulator is reached.
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(cfg.scope.Region))
	if err != nil {
		return fmt.Errorf("load AWS configuration: %w", err)
	}
	// AssumeRoleWithWebIdentity is not signed; the web identity token is the credential.
	stsClient := sts.NewFromConfig(awsCfg, func(o *sts.Options) { o.Credentials = aws.AnonymousCredentials{} })
	minter := &registrytoken.Minter{
		STS: stsClient,
		NewECR: func(creds aws.Credentials) registrytoken.ECRClient {
			return ecr.NewFromConfig(awsCfg, func(o *ecr.Options) {
				o.Credentials = credentials.StaticCredentialsProvider{Value: creds}
			})
		},
		RoleARN: cfg.roleARN,
		Scope:   cfg.scope,
		WebIdentityToken: func() (string, error) {
			raw, err := os.ReadFile(cfg.tokenFile)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(raw)), nil
		},
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.metricsAddr},
		HealthProbeBindAddress: cfg.healthProbeAddr,
		LeaderElection:         cfg.leaderElect,
		LeaderElectionID:       "registry-token-minter.runtime.getloopscale.com",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			// Only the namespaces that opted into the policy-controller.
			&corev1.Namespace{}: {Label: labels.SelectorFromSet(labels.Set{registrytoken.LabelImageSignatureInclude: "true"})},
		}},
		// Secrets are read from the API server: the minter may get one Secret name, and
		// has no list or watch on Secrets to feed an informer with.
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	reconciler := &registrytoken.Reconciler{
		Client:       mgr.GetClient(),
		Minter:       minter,
		SecretName:   cfg.secretName,
		RegistryHost: cfg.registryHost,
		Now:          time.Now,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the controller: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}
	ctrl.Log.WithName("setup").Info("starting registry-token-minter",
		"roleARN", cfg.roleARN, "region", cfg.scope.Region, "repositoryPrefix", cfg.scope.RepositoryPrefix,
		"registryHost", cfg.registryHost, "secretName", cfg.secretName)
	return mgr.Start(ctrl.SetupSignalHandler())
}
