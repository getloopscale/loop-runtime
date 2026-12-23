// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// HPAProjection is the HorizontalPodAutoscaler KEDA 2.21.2 derives from a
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

// kedaHPAMinReplicas and kedaHPAMaxReplicas are KEDA 2.21.2's defaults
// (apis/keda/v1alpha1/scaledobject_types.go).
const (
	kedaHPAMinReplicas = 1
	kedaHPAMaxReplicas = 100
)

// ProjectScaledObject returns the HPA KEDA derives from a ScaledObject
// manifest. routes holds the InterceptorRoute manifests by name, for the
// external-push trigger, whose metrics the route defines. It refuses a trigger
// whose projection it does not know.
func ProjectScaledObject(body []byte, routes map[string][]byte) (HPAProjection, error) {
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
			// KEDA 2.18 removed metadata.type; 2.21.2 refuses to build the scaler that sets
			// it, and with it every scaler of the ScaledObject (pkg/scalers/cpu_memory_scaler.go,
			// scalersconfig/typed_config.go setValue).
			if _, ok := tr.Metadata["type"]; ok {
				return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d (%s) sets metadata.type, which KEDA 2.21.2 refuses; use metricType", i, tr.Type)
			}
			metricType := tr.MetricType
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
		case "external-push":
			metrics, err := projectInterceptorRoute(i, tr.MetricType, tr.Metadata["interceptorRoute"], routes)
			if err != nil {
				return HPAProjection{}, err
			}
			p.Metrics = append(p.Metrics, metrics...)
		default:
			return HPAProjection{}, fmt.Errorf("manifests: ScaledObject trigger %d: no known HPA projection for type %q", i, tr.Type)
		}
	}
	// KEDA sorts the HPA's metrics by type, External before Resource (controllers/keda/hpa.go,
	// getScaledObjectMetricSpecs), with an unstable sort; the projection orders them by type,
	// then by name, so a comparison with a live HPA sorts its metrics the same way.
	slices.SortFunc(p.Metrics, func(a, b ProjectedMetric) int {
		if c := cmp.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return p, nil
}

// projectInterceptorRoute returns the metrics of the external-push trigger at index i that
// names route. keda-add-ons-http 0.16.1 answers GetMetricSpec with one metric per scaling
// metric of the InterceptorRoute, concurrency first, named http_<route>_concurrency and
// http_<route>_rate, the target value as the target (scaler/handlers.go, scaler/naming.go);
// KEDA prefixes s<i>- and takes AverageValue when the trigger names no metricType
// (pkg/scalers/external_scaler.go, buildMetricSpecs).
func projectInterceptorRoute(i int, metricType, route string, routes map[string][]byte) ([]ProjectedMetric, error) {
	body, ok := routes[route]
	if route == "" || !ok {
		return nil, fmt.Errorf("manifests: ScaledObject trigger %d (external-push): InterceptorRoute %q is not in the render", i, route)
	}
	var ir struct {
		Spec struct {
			ScalingMetric struct {
				Concurrency *struct {
					TargetValue int32 `json:"targetValue"`
				} `json:"concurrency"`
				RequestRate *struct {
					TargetValue int32 `json:"targetValue"`
				} `json:"requestRate"`
			} `json:"scalingMetric"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(body, &ir); err != nil {
		return nil, fmt.Errorf("manifests: InterceptorRoute %s: %w", route, err)
	}
	targetType := metricType
	switch targetType {
	case "":
		targetType = "AverageValue"
	case "AverageValue", "Value":
	default:
		return nil, fmt.Errorf("manifests: ScaledObject trigger %d (external-push): metricType %q, want Value or AverageValue", i, metricType)
	}
	var out []ProjectedMetric
	if c := ir.Spec.ScalingMetric.Concurrency; c != nil {
		out = append(out, ProjectedMetric{Source: "External", Name: fmt.Sprintf("s%d-http_%s_concurrency", i, route), TargetType: targetType, Target: fmt.Sprintf("%d", c.TargetValue)})
	}
	if rr := ir.Spec.ScalingMetric.RequestRate; rr != nil {
		out = append(out, ProjectedMetric{Source: "External", Name: fmt.Sprintf("s%d-http_%s_rate", i, route), TargetType: targetType, Target: fmt.Sprintf("%d", rr.TargetValue)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("manifests: InterceptorRoute %s has no scaling metric", route)
	}
	return out, nil
}

// cronTimeFormat and kedaNormalize reproduce the metric name KEDA 2.21.2
// gives a cron trigger (parseCronTimeFormat, util.NormalizeString).
func cronTimeFormat(s string) string {
	return strings.NewReplacer(" ", "", "*", "x", "/", "Sl", "?", "Qm", ",", "Cm").Replace(s)
}

func kedaNormalize(s string) string {
	return strings.NewReplacer("/", "-", ".", "-", ":", "-", "%", "-", "(", "-", ")", "-").Replace(s)
}
