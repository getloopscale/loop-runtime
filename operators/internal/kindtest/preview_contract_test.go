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

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// The names of the preview contract of #1967 (issue comment 8208968388), bound in this file
// alone, so a change of the contract is a change here.

// previewRouterPort is the preview entry point's container port on a router pod.
const previewRouterPort = previewPort

// previewInstanceHeader is the header a twin matches, naming the candidate's instance.
const previewInstanceHeader = celldelivery.InstanceHeader

// previewTwinName is the name of the twin of stable route stable for instance id.
func previewTwinName(stable, id string) string { return celldelivery.PreviewRouteName(stable, id) }

// previewIsTheOnlyEntryPoint says whether entryPoints are exactly the preview entry point.
func previewIsTheOnlyEntryPoint(entryPoints []string) bool {
	return celldelivery.IsPreview(entryPoints)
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

// switchRouterProver is the operator's route prover over prober: websecure for the stable route;
// a candidate's twin is asked on the port each Served names.
func switchRouterProver(prober routes.Prober) releaseapply.RouterProver {
	return releaseapply.RouterProver{Routers: prober}
}

// bindPreview gives the operator what the cell operator gives its release operator for a
// server's second revision: the preview settings it takes from --router-preview-port,
// --router-preview-tls-option and the routers' namespace, without which it derives no twin and
// a candidate server is never proven, and the same routers as the probe its retirement asks
// (release_operator.go RouteConvergence), without which no instance it replaced is retired.
func bindPreview(o *sequenceOperator, prober routes.Prober) {
	o.applier.PreviewPort = previewRouterPort
	o.applier.PreviewTLSOption = "preview"
	o.applier.RouterNamespace = routerNamespace
	o.applier.RouteConvergence = prober
}

func toUnstructured(s *corev1.Service) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(s)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}
