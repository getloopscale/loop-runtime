// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// ClusterCredentialGVR is the GroupVersionResource for ClusterCredential CRDs.
var ClusterCredentialGVR = schema.GroupVersionResource{
	Group:    "runtime.getloopscale.com",
	Version:  "v1",
	Resource: "clustercredentials",
}

// K8sCellStore reads CellConfigs from ClusterCredential CRDs on the management cluster.
// Each ClusterCredential with status.connected=true becomes a Cell.
type K8sCellStore struct {
	client    dynamic.Interface
	namespace string // namespace where ClusterCredentials live
}

// NewK8sCellStore creates a CellStore backed by the K8s API.
// Pass nil restConfig to use in-cluster config (for pods running on
// the mgmt cluster reading ClusterCredential CRDs from themselves).
func NewK8sCellStore(restConfig *rest.Config, namespace string) (*K8sCellStore, error) {
	if restConfig == nil {
		var err error
		restConfig, err = rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("k8s cell store: in-cluster config: %w", err)
		}
	}
	client, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("k8s cell store: create dynamic client: %w", err)
	}
	return &K8sCellStore{
		client:    client,
		namespace: namespace,
	}, nil
}

// LoadCells reads all ClusterCredential CRDs and returns connected cells as CellConfigs.
func (s *K8sCellStore) LoadCells(ctx context.Context) ([]CellConfig, error) {
	list, err := s.client.Resource(ClusterCredentialGVR).Namespace(s.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s cell store: list ClusterCredentials: %w", err)
	}

	metrics.ClusterCredentialStatus.Reset()
	metrics.ClusterCredentialArgoCDServer.Reset()
	var cells []CellConfig
	for _, item := range list.Items {
		publishCredentialStatus(item)
		cell, ok := extractCellConfig(item)
		if ok {
			cells = append(cells, cell)
		}
	}
	return cells, nil
}

// CellDelivery reads how the cell receives its releases from the ClusterCredentials that
// name it, connected or not: a cell does not change how it delivers by losing its
// connection. A cell no credential names, or whose credentials disagree, is an error.
func (s *K8sCellStore) CellDelivery(ctx context.Context, cellID string) (CellDelivery, error) {
	list, err := s.client.Resource(ClusterCredentialGVR).Namespace(s.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s cell store: list ClusterCredentials for the delivery of %s: %w", cellID, err)
	}
	return cellDeliveryOf(list.Items, cellID)
}

func cellDeliveryOf(items []unstructured.Unstructured, cellID string) (CellDelivery, error) {
	var found CellDelivery
	for _, item := range items {
		id, _, _ := unstructured.NestedString(item.Object, "spec", "cellID")
		if id != cellID {
			continue
		}
		delivery, _, _ := unstructured.NestedString(item.Object, "spec", "delivery")
		if delivery == "" {
			delivery = string(DeliveryGitOps)
		}
		if found != "" && CellDelivery(delivery) != found {
			return "", fmt.Errorf("k8s cell store: the ClusterCredentials of %s disagree on its delivery (%s and %s)", cellID, found, delivery)
		}
		found = CellDelivery(delivery)
	}
	if found == "" {
		return "", fmt.Errorf("k8s cell store: no ClusterCredential names the cell %q", cellID)
	}
	return found, nil
}

// publishCredentialStatus records whether a ClusterCredential is connected. LoadCells
// leaves a disconnected cell out of its result, so the gauge is where it stays visible.
func publishCredentialStatus(obj unstructured.Unstructured) {
	cellID, _, _ := unstructured.NestedString(obj.Object, "spec", "cellID")
	if cellID == "" {
		return
	}
	status := 0.0
	if connected, _, _ := unstructured.NestedBool(obj.Object, "status", "connected"); connected {
		status = 1
	}
	metrics.ClusterCredentialStatus.WithLabelValues(cellID).Set(status)

	argocd, _, _ := unstructured.NestedBool(obj.Object, "spec", "scope", "argocd")
	server, _, _ := unstructured.NestedString(obj.Object, "spec", "apiServer")
	if argocd && server != "" {
		metrics.ClusterCredentialArgoCDServer.WithLabelValues(cellID, server).Set(1)
	}
}

// extractCellConfig converts an unstructured ClusterCredential CR to CellConfig.
// MEET-053 A-01: Reads all fields from spec (not labels). Returns false if
// the CR is not connected or has no cellID.
func extractCellConfig(obj unstructured.Unstructured) (CellConfig, bool) {
	// Only include connected cells.
	connected, found, _ := unstructured.NestedBool(obj.Object, "status", "connected")
	if !found || !connected {
		return CellConfig{}, false
	}

	// CellID from spec.cellID (not from labels — MEET-053 fix B9).
	cellID, _, _ := unstructured.NestedString(obj.Object, "spec", "cellID")
	if cellID == "" {
		return CellConfig{}, false
	}

	// Connection details from spec.
	apiServer, _, _ := unstructured.NestedString(obj.Object, "spec", "apiServer")

	// Kubeconfig Secret reference from spec.secretRef.
	secretName, _, _ := unstructured.NestedString(obj.Object, "spec", "secretRef", "name")
	secretNS, _, _ := unstructured.NestedString(obj.Object, "spec", "secretRef", "namespace")

	// The CRD defaults an absent spec.delivery to GitOps; the reader says the same, so a
	// ClusterCredential read before the CRD carried the field means what it always meant.
	delivery, _, _ := unstructured.NestedString(obj.Object, "spec", "delivery")
	if delivery == "" {
		delivery = string(DeliveryGitOps)
	}

	argocd, _, _ := unstructured.NestedBool(obj.Object, "spec", "scope", "argocd")

	// Ingress domain from label (operational metadata, not spec).
	ingressDomain := obj.GetLabels()["runtime.getloopscale.com/ingress-domain"]

	return CellConfig{
		CellID:             cellID,
		APIServer:          apiServer,
		IngressDomain:      ingressDomain,
		SecretRefName:      secretName,
		SecretRefNamespace: secretNS,
		Delivery:           CellDelivery(delivery),
		ArgoCD:             argocd,
	}, true
}
