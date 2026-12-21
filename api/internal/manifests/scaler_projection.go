// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"
)

// HPAProjection is the HorizontalPodAutoscaler KEDA 2.16.1 derives from a
// ScaledObject: its bounds and its metric specs. The health check of a
// ScaledObject compares the HPA KEDA wrote against this projection.
//
// The projection is not the ScaledObject's configuration: KEDA raises a
// minimum of zero to one in the HPA (GetHPAMinReplicas), and a cron trigger's
// desiredReplicas reaches only the metric value (pkg/scalers/cron_scaler.go),
// so two configurations can project the same HPA.
type HPAProjection struct {
	MinReplicas int32
	MaxReplicas int32
	Metrics     []ProjectedMetric
}

// ProjectedMetric is one metric spec of the derived HPA.
type ProjectedMetric struct {
	Source     string // Resource or External
	Name       string
	TargetType string // Utilization, AverageValue or Value
	Target     string
}

// kedaHPAMinReplicas and kedaHPAMaxReplicas are KEDA 2.16.1's defaults
// (apis/keda/v1alpha1/scaledobject_types.go).
const (
	kedaHPAMinReplicas = 1
	kedaHPAMaxReplicas = 100
)

// ProjectScaledObject returns the HPA KEDA derives from a ScaledObject
// manifest. It refuses a trigger whose projection it does not know.
func ProjectScaledObject(body []byte) (HPAProjection, error) {
	var so struct {
		Spec struct {
			MinReplicaCount *int32 `json:"minReplicaCount"`
			MaxReplicaCount *int32 `json:"maxReplicaCount"`
			Triggers        []struct {
				Type       string            `json:"type"`
				MetricType string            `json:"metricType"`
				Metadata   map[string]string `json:"metadata"`
			} `json:"triggers"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(body, &so); err != nil {
		return HPAProjection{}, fmt.Errorf("manifests: ScaledObject: %w", err)
	}
	p := HPAProjection{MinReplicas: kedaHPAMinReplicas, MaxReplicas: kedaHPAMaxReplicas}
	if m := so.Spec.MinReplicaCount; m != nil && *m > 0 {
		p.MinReplicas = *m
	}
	if m := so.Spec.MaxReplicaCount; m != nil {
		p.MaxReplicas = *m
	}
	if len(so.Spec.Triggers) == 0 {
		return HPAProjection{}, fmt.Errorf("manifests: ScaledObject has no trigger")
	}
	for i, tr := range so.Spec.Triggers {
		switch tr.Type {
		case "cpu", "memory":
			metricType := tr.MetricType
			if metricType == "" {
				metricType = tr.Metadata["type"]
			}
			if metricType == "" || tr.Metadata["value"] == "" {
				return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d (%s) has no metric type or value", i, tr.Type)
			}
			p.Metrics = append(p.Metrics, ProjectedMetric{Source: "Resource", Name: tr.Type, TargetType: metricType, Target: tr.Metadata["value"]})
		case "cron":
			tz, start, end := tr.Metadata["timezone"], tr.Metadata["start"], tr.Metadata["end"]
			if tz == "" || start == "" || end == "" {
				return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d (cron) needs timezone, start and end", i)
			}
			// KEDA's GetMetricTargetType: AverageValue when metricType is absent,
			// Utilization refused; the HPA takes Value or AverageValue.
			targetType := tr.MetricType
			switch targetType {
			case "":
				targetType = "AverageValue"
			case "AverageValue", "Value":
			default:
				return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d (cron): metricType %q, want Value or AverageValue", i, tr.MetricType)
			}
			name := kedaNormalize(fmt.Sprintf("cron-%s-%s-%s", tz, cronTimeFormat(start), cronTimeFormat(end)))
			p.Metrics = append(p.Metrics, ProjectedMetric{Source: "External", Name: fmt.Sprintf("s%d-%s", i, name), TargetType: targetType, Target: "1"})
		default:
			return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d: no known HPA projection for type %q", i, tr.Type)
		}
	}
	return p, nil
}

// cronTimeFormat and kedaNormalize reproduce the metric name KEDA 2.16.1
// gives a cron trigger (parseCronTimeFormat, util.NormalizeString).
func cronTimeFormat(s string) string {
	return strings.NewReplacer(" ", "", "*", "x", "/", "Sl", "?", "Qm").Replace(s)
}

func kedaNormalize(s string) string {
	return strings.NewReplacer("/", "-", ".", "-", ":", "-", "%", "-", "(", "-", ")", "-").Replace(s)
}
