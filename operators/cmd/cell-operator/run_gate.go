// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/rungate"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// runGateDrain bounds the wait for the admissions in flight once the gate is told to stop.
const runGateDrain = 10 * time.Second

// tokenReviewer reviews a pod's token with the API server, for the gate's audience alone.
type tokenReviewer struct{ clientset kubernetes.Interface }

func (r tokenReviewer) Review(ctx context.Context, token string) (*authenticationv1.TokenReviewStatus, error) {
	review, err := r.clientset.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{rungate.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	return &review.Status, nil
}

// runRunGate serves the cell's run gate (operators/internal/rungate) over TLS until ctx ends.
func runRunGate(ctx context.Context, cfg config, restCfg *rest.Config) error {
	log := ctrl.Log.WithName("run-gate")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			return fmt.Errorf("register the scheme: %w", err)
		}
	}
	kube, err := boundedClient(restCfg, scheme, cfg.requestTimeout)
	if err != nil {
		return err
	}
	bounded := rest.CopyConfig(restCfg)
	bounded.Timeout = cfg.requestTimeout
	clientset, err := kubernetes.NewForConfig(bounded)
	if err != nil {
		return fmt.Errorf("create the token review client: %w", err)
	}
	creds := &cellapi.FileCredentials{CertFile: cfg.certFile(), KeyFile: cfg.keyFile(), ServerCAFile: cfg.serverCAFile()}
	if err := creds.Load(); err != nil {
		return fmt.Errorf("load the cell's credentials from %s: %w", cfg.credentialsDir, err)
	}
	gateway, err := cellapi.NewClient(cellapi.ClientConfig{BaseURL: cfg.gatewayURL, Transport: creds, Timeout: cfg.requestTimeout, MaxClaimBytes: cfg.maxClaimBytes})
	if err != nil {
		return err
	}
	server := &rungate.Server{Reviewer: tokenReviewer{clientset: clientset}, Reader: kube, API: gateway}
	watcher, err := certwatcher.New(cfg.tlsCertFile(), cfg.tlsKeyFile())
	if err != nil {
		return fmt.Errorf("load the serving key pair from %s: %w", cfg.tlsDir, err)
	}
	ln, err := net.Listen("tcp", cfg.runGateAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.runGateAddr, err)
	}
	var ready atomic.Bool
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "the run gate is not serving", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	servers := []*http.Server{
		{Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10,
			TLSConfig: &tls.Config{GetCertificate: watcher.GetCertificate, MinVersion: tls.VersionTLS12}},
		{Addr: cfg.healthProbeAddr, Handler: health, ReadHeaderTimeout: 10 * time.Second},
	}
	errs := make(chan error, 3)
	go func() { errs <- watcher.Start(ctx) }()
	go func() { errs <- servers[0].ServeTLS(ln, "", "") }()
	go func() { errs <- servers[1].ListenAndServe() }()
	ready.Store(true)
	log.Info("serving the run gate", "address", cfg.runGateAddr, "cell", cfg.cellID, "gateway", cfg.gatewayURL)
	var stop error
	select {
	case <-ctx.Done():
	case stop = <-errs:
		if errors.Is(stop, http.ErrServerClosed) {
			stop = nil
		}
	}
	ready.Store(false)
	shutdown, cancel := context.WithTimeout(context.Background(), runGateDrain)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdown); err != nil && stop == nil {
			stop = fmt.Errorf("shut the run gate down: %w", err)
		}
	}
	return stop
}
