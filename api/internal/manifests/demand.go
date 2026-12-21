// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

// ResourceDemand is the CPU and memory the pods of a render request from their
// cell: what the scheduler has to find room for (#1027).
type ResourceDemand struct {
	CPUMillis   int64
	MemoryBytes int64
}

// Demand is what the workloads input renders to request: for each Deployment
// and Rollout, its replicas (or, when an autoscaler owns them, the floor the
// autoscaler holds) times the requests of its pod. It reads the
// rendered manifests, so every container the renderer puts in a pod counts,
// and a pod's init containers count as the scheduler counts them (the larger
// of their largest request and the sum of the regular containers).
func Demand(input RenderInput) (ResourceDemand, error) {
	docs, err := RenderDocs(input)
	if err != nil {
		return ResourceDemand{}, err
	}
	floors, err := autoscalerFloors(docs)
	if err != nil {
		return ResourceDemand{}, err
	}
	var total ResourceDemand
	for _, doc := range docs {
		if doc.Kind != "Deployment" && doc.Kind != "Rollout" {
			continue
		}
		d, err := workloadDemand(doc.YAML, floors[doc.Name])
		if err != nil {
			return ResourceDemand{}, fmt.Errorf("manifests: demand of %s %s: %w", doc.Kind, doc.Name, err)
		}
		total.CPUMillis += d.CPUMillis
		total.MemoryBytes += d.MemoryBytes
	}
	return total, nil
}

// AppsDemand is Demand for apps alone, where the caller has no route settings
// yet (a deploy request before its build). The placeholders below shape routes
// and certificates, never a pod, so the demand is the one the full render of
// the same apps gives.
func AppsDemand(apps []AppManifestInput, leanResources bool) (ResourceDemand, error) {
	return Demand(RenderInput{
		TenantID:            "demand",
		ProjectID:           "demand",
		Environment:         "demand",
		BaseDomain:          "demand.invalid",
		ClusterIssuerName:   "demand",
		Plan:                "starter",
		AppRequestBodyLimit: NoRequestBodyLimit,
		Apps:                apps,
		ProgressiveDelivery: true,
		LeanResources:       leanResources,
	})
}

// DefaultAppDemand is the demand of one app that declares nothing: the
// renderer's default replicas and requests. A new tenant reserves it on the
// cell placement picks.
func DefaultAppDemand(leanResources bool) (ResourceDemand, error) {
	return AppsDemand([]AppManifestInput{{Name: "app", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.invalid/app:demand"}}, leanResources)
}

type podContainer struct {
	Resources struct {
		Requests map[string]string `json:"requests"`
	} `json:"resources"`
}

// autoscalerFloors maps each autoscaled workload to the fewest replicas its
// autoscalers hold it at.
func autoscalerFloors(docs []K8sDoc) (map[string]int64, error) {
	floors := map[string]int64{}
	for _, doc := range docs {
		var s struct {
			Spec struct {
				ScaleTargetRef struct {
					Name string `json:"name"`
				} `json:"scaleTargetRef"`
				MinReplicas     *int64 `json:"minReplicas"`
				MinReplicaCount *int64 `json:"minReplicaCount"`
				Replicas        *struct {
					Min *int64 `json:"min"`
				} `json:"replicas"`
			} `json:"spec"`
		}
		var floor *int64
		switch doc.Kind {
		case "HorizontalPodAutoscaler", "ScaledObject", "HTTPScaledObject":
			if err := yaml.Unmarshal([]byte(doc.YAML), &s); err != nil {
				return nil, fmt.Errorf("manifests: demand of %s %s: %w", doc.Kind, doc.Name, err)
			}
		default:
			continue
		}
		switch {
		case s.Spec.MinReplicas != nil:
			floor = s.Spec.MinReplicas
		case s.Spec.MinReplicaCount != nil:
			floor = s.Spec.MinReplicaCount
		case s.Spec.Replicas != nil && s.Spec.Replicas.Min != nil:
			floor = s.Spec.Replicas.Min
		}
		if floor != nil && *floor > floors[s.Spec.ScaleTargetRef.Name] {
			floors[s.Spec.ScaleTargetRef.Name] = *floor
		}
	}
	return floors, nil
}

// workloadDemand is the demand of one Deployment or Rollout. A workload that
// declares no replicas starts at one, the API server's default, and its
// autoscaler raises it to floor.
func workloadDemand(body string, floor int64) (ResourceDemand, error) {
	var w struct {
		Spec struct {
			Replicas *int64 `json:"replicas"`
			Template struct {
				Spec struct {
					Containers     []podContainer `json:"containers"`
					InitContainers []podContainer `json:"initContainers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(body), &w); err != nil {
		return ResourceDemand{}, err
	}
	replicas := max(int64(1), floor)
	if w.Spec.Replicas != nil {
		replicas = *w.Spec.Replicas
	}
	var pod, init ResourceDemand
	for _, c := range w.Spec.Template.Spec.Containers {
		d, err := containerDemand(c)
		if err != nil {
			return ResourceDemand{}, err
		}
		pod.CPUMillis += d.CPUMillis
		pod.MemoryBytes += d.MemoryBytes
	}
	for _, c := range w.Spec.Template.Spec.InitContainers {
		d, err := containerDemand(c)
		if err != nil {
			return ResourceDemand{}, err
		}
		init.CPUMillis = max(init.CPUMillis, d.CPUMillis)
		init.MemoryBytes = max(init.MemoryBytes, d.MemoryBytes)
	}
	return ResourceDemand{
		CPUMillis:   replicas * max(pod.CPUMillis, init.CPUMillis),
		MemoryBytes: replicas * max(pod.MemoryBytes, init.MemoryBytes),
	}, nil
}

func containerDemand(c podContainer) (ResourceDemand, error) {
	var d ResourceDemand
	if raw, ok := c.Resources.Requests["cpu"]; ok {
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return ResourceDemand{}, fmt.Errorf("cpu request %q: %w", raw, err)
		}
		d.CPUMillis = q.MilliValue()
	}
	if raw, ok := c.Resources.Requests["memory"]; ok {
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return ResourceDemand{}, fmt.Errorf("memory request %q: %w", raw, err)
		}
		d.MemoryBytes = q.Value()
	}
	return d, nil
}
