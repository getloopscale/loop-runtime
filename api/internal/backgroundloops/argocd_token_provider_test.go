// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocd"
)

// An install without loop-runtime-api-tokens is broken: the API may not create it, and a static
// ARGOCD_TOKEN in its place is a long-lived credential (#1402). Startup fails and names the
// Secret instead of running on that token.
func TestArgoCDTokenProviderFailsStartupWithoutTheTokenSecret(t *testing.T) {
	cfg := config.Config{ArgocdURL: "http://argocd.invalid", ArgocdToken: "static-long-lived"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	provider, err := argoCDTokenProviderOn(cfg, fake.NewClientset(), logger)

	if !errors.Is(err, argocd.ErrTokenSecretMissing) {
		t.Fatalf("argoCDTokenProviderOn() = (%v, %v), want ErrTokenSecretMissing", provider, err)
	}
	if !strings.Contains(err.Error(), "loop-runtime-system/loop-runtime-api-tokens") {
		t.Errorf("the error %q does not name the missing Secret", err)
	}
	if provider != nil {
		t.Error("a provider came back with the error")
	}
}

func TestArgoCDTokenProviderStartsWhenTheInstallWroteTheSecret(t *testing.T) {
	cfg := config.Config{ArgocdURL: "http://argocd.invalid"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokens := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-api-tokens", Namespace: "loop-runtime-system"}}

	provider, err := argoCDTokenProviderOn(cfg, fake.NewClientset(tokens), logger)

	if err != nil || provider == nil {
		t.Fatalf("argoCDTokenProviderOn() = (%v, %v), want a provider", provider, err)
	}
	if stopper, ok := provider.(interface{ Stop() }); ok {
		stopper.Stop()
	}
}
