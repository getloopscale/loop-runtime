// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package backgroundloops builds the platform's background loops (build
// reconcile, reapers, release convergence, pruners, domain lifecycle) and the
// cluster clients they drive, ONCE, for both binaries that can run them: the
// API (when it holds the loops lease) and the controller.
//
// It exists because each binary used to wire the loop graph by hand, and the
// copies drifted: the controller's lacked the deploy-event outbox writers
// (deploy.failed / deploy.succeeded webhooks), the submitter's per-environment
// Fulcio audience, the self-healing ArgoCD token, and the
// audit-log pruner, build GC, cell metrics and domain loops. Whichever binary
// ran the loops decided whether deploy webhooks fired.
//
// The ports the loops drive must be wired to real implementations — the fakes
// that once stood in for them were REMOVED from production code, and a
// composition that reached for one would compile against nothing.
// Real implementations are required:
//   - WorkflowSubmitter → api/internal/builds/argo/workflow_submitter.go
//   - GitOpsPusher      → api/internal/gitops/gitea_pusher.go
//   - SyncClient        → api/internal/release/argocd/sync_client.go
package backgroundloops

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/gitops"
	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/orchestrationbreaker"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocd"
)

// NewWorkflowSubmitter builds the circuit-breaker-wrapped Argo Workflows
// submitter for the build cluster, with every submitter setting the
// configuration carries (per-environment Fulcio audience, cosign
// keyless/attestation).
func NewWorkflowSubmitter(cfg config.Config, logger *slog.Logger) (*orchestrationbreaker.CircuitBreakerWorkflowSubmitter, error) {
	raw, err := argo.NewWorkflowSubmitter(workflowSubmitterConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("workflow submitter: %w", err)
	}
	if cfg.CosignKeyless {
		logger.Info("cosign keyless mode ENABLED",
			"fulcio_url", cfg.CosignFulcioURL,
			"rekor_url", cfg.CosignRekorURL,
			"attest_enabled", cfg.CosignAttestEnabled)
	}
	// Fail fast against an Argo outage instead of retrying every deploy.
	return orchestrationbreaker.NewCircuitBreakerWorkflowSubmitter(raw, circuitBreaker(cfg), logger), nil
}

// NewSyncClient builds the circuit-breaker-wrapped ArgoCD sync client. It
// authenticates with the self-healing KubeMintingTokenProvider when the mgmt
// cluster and the argocd-refresh-credentials Secret are reachable, and falls
// back to the static cfg.ArgocdToken otherwise. transport is shared pooling
// for the secure case; nil uses the default transport. A configured CA that
// cannot be used is an error: the client never falls back to insecure TLS.
//
// The token provider comes back too (nil on the static token), for the deploy routes and
// the deep health to report a provider that holds no token yet.
func NewSyncClient(cfg config.Config, transport *http.Transport, logger *slog.Logger) (*orchestrationbreaker.CircuitBreakerSyncClient, argocd.TokenProvider, error) {
	httpClient := &http.Client{Timeout: cfg.ArgocdClientTimeout}
	if cfg.ArgocdInsecure {
		// Local k3d only: cert-manager cannot issue for *.loop-runtime.local. Production
		// sets ArgocdInsecure=false (audit SEC-101).
		httpClient.Transport = &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402 expected: local k3d only (cfg.ArgocdInsecure gates)
		}
	} else if transport != nil {
		httpClient.Transport = transport
	}
	syncCfg := argocd.SyncClientConfig{
		BaseURL:    cfg.ArgocdURL,
		Insecure:   cfg.ArgocdInsecure,
		HTTPClient: httpClient,
	}
	provider, err := newArgoCDTokenProvider(cfg, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("deployment sync client: %w", err)
	}
	if provider != nil {
		syncCfg.TokenProvider = provider
	} else {
		syncCfg.Token = cfg.ArgocdToken
	}
	raw, err := argocd.NewSyncClient(syncCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("deployment sync client: %w", err)
	}
	return orchestrationbreaker.NewCircuitBreakerSyncClient(raw, circuitBreaker(cfg), logger).WithDiagnostics(raw), provider, nil
}

// NewGitOpsPusher builds the Gitea pusher manifests are committed through.
func NewGitOpsPusher(cfg config.Config) *gitops.GiteaGitOpsPusher {
	return gitops.NewGiteaGitOpsPusher(gitops.GiteaGitOpsPusherConfig{
		BaseURL: cfg.GiteaURL,
		Token:   cfg.GiteaToken,
		OrgName: cfg.GiteaOrg,
	})
}

func circuitBreaker(cfg config.Config) orchestrationbreaker.CircuitBreakerConfig {
	return orchestrationbreaker.CircuitBreakerConfig{
		OpenThreshold:  cfg.CBOpenThreshold,
		CloseThreshold: cfg.CBCloseThreshold,
		RetryInterval:  cfg.CBRetryInterval,
	}
}

// newArgoCDTokenProvider returns a started KubeMintingTokenProvider, or nil
// (static token) when the mgmt cluster or its credentials are unreachable.
// Both failures are logged: a stale static token keeps working until ArgoCD
// rejects it. A missing token Secret is an error: see argoCDTokenProviderOn.
func newArgoCDTokenProvider(cfg config.Config, logger *slog.Logger) (argocd.TokenProvider, error) {
	restCfg, err := k8s.RestConfig(cfg.MgmtKubeconfig, cfg.MgmtKubeContext)
	if err != nil {
		logger.Warn("argocd token provider: no mgmt cluster config, using static token", "error", err)
		return nil, nil
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Warn("argocd token provider: cannot build mgmt kube client, using static token", "error", err)
		return nil, nil
	}
	return argoCDTokenProviderOn(cfg, clientset, logger)
}

// argoCDTokenProviderOn starts the KubeMintingTokenProvider on clientset. Without the
// token Secret the install is broken: the API may not create it (#1402), and running on
// the static ARGOCD_TOKEN would put a long-lived credential in its place, so it is an
// error that names the Secret and stops startup.
func argoCDTokenProviderOn(cfg config.Config, clientset kubernetes.Interface, logger *slog.Logger) (argocd.TokenProvider, error) {
	provider, err := argocd.NewKubeMintingTokenProvider(argocd.KubeMintingConfig{
		ArgoCDBaseURL: cfg.ArgocdURL,
		Insecure:      cfg.ArgocdInsecure,
		KubeClient:    clientset,
		Logger:        logger,
	})
	if errors.Is(err, argocd.ErrTokenSecretMissing) {
		return nil, fmt.Errorf("argocd token provider: %w; the install writes it (loop-runtime-ops seed argocd-token, or an empty Secret before the API starts)", err)
	}
	if err != nil {
		logger.Warn("argocd token provider: NewKubeMintingTokenProvider failed, using static token", "error", err)
		return nil, nil
	}
	provider.Start(context.Background())
	logger.Info("argocd token provider: KubeMintingTokenProvider active (self-healing)", "argocd_url", cfg.ArgocdURL)
	return provider, nil
}

// workflowSubmitterConfig is the build cluster submitter's share of the configuration.
func workflowSubmitterConfig(cfg config.Config) argo.WorkflowSubmitterConfig {
	return argo.WorkflowSubmitterConfig{
		ObjectStoreIRSA:       cfg.ObjectStoreAWSCredentials,
		StaticAssetsBucket:    cfg.StaticAssetsBucket,
		Kubeconfig:            cfg.BuildKubeconfig,
		Context:               cfg.BuildKubeContext,
		RegistryURL:           cfg.RegistryURL,
		RegistryInsecure:      cfg.RegistryInsecure,
		BaseDomain:            cfg.BaseDomain,
		CosignKeyless:         cfg.CosignKeyless,
		CosignAttestEnabled:   cfg.CosignAttestEnabled,
		CosignFulcioURL:       cfg.CosignFulcioURL,
		CosignRekorURL:        cfg.CosignRekorURL,
		CosignInsecureSkipSCT: cfg.CosignInsecureSkipSCT,
		CosignImage:           cfg.CosignImage,
		WorkspaceStorageClass: cfg.BuildWorkspaceStorageClass,
		SyftImage:             cfg.SyftImage,
		Env:                   cfg.Env, // sec-010: per-environment Fulcio audience
	}
}
