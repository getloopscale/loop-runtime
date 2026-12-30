// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// The names of the preview contract of #1967 (issue comment 8208968388), bound in this file
// alone. RED: the operator's track has not defined them yet, so they are spelled here from the
// contract and are to be bound to celldelivery and routes once it lands.

// previewRouterPort is the preview entry point's container port on a router pod.
const previewRouterPort = previewPort

// previewInstanceHeader is the header a twin matches, naming the candidate's instance.
const previewInstanceHeader = instanceHeader

// previewTwinName is the name of the twin of stable route stable for instance id.
func previewTwinName(stable, id string) string { return stable + "-p-" + id }

// previewIsTheOnlyEntryPoint says whether entryPoints are exactly the preview entry point.
func previewIsTheOnlyEntryPoint(entryPoints []string) bool {
	return len(entryPoints) == 1 && entryPoints[0] == "preview"
}

// switchProber is the route prover the cell's release operator runs: every router pod, on
// websecure for the stable route.
func switchProber(t *testing.T) routes.Prober {
	t.Helper()
	k, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	return routes.Prober{Kube: k, Namespace: routerNamespace, Selector: routerSelector, Config: operatorCfg, Port: "8443", Consecutive: 3}
}

// switchRouterProver is the operator's route prover over prober. RED: the operator's track
// adds the preview port as RouterProver.PreviewPort (--router-preview-port), set here to
// previewRouterPort once it lands; without it a candidate is never proven.
func switchRouterProver(prober routes.Prober) releaseapply.RouterProver {
	return releaseapply.RouterProver{Routers: prober}
}

func toUnstructured(s *corev1.Service) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(s)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}
