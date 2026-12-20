// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"fmt"
	"math"
	"net/http"
	"strings"
)

// The classes of a failed deploy. A refusal by the plan or by a rate limit bounds the apps
// a tenant may have, whatever the clusters could hold, so it is named first.
const (
	FailurePlanLimit   = "plan-limit"
	FailureRateLimited = "rate-limited"
	FailureAPI5xx      = "api-5xx"
	FailureAPI4xx      = "api-4xx"
	FailureBuild       = "build-failed"
	FailureOther       = "error"
)

// ClassifyFailure names the class of a deploy that failed in phase, with the HTTP status the
// API answered (0 when the failure was no answer) and the error's message.
func ClassifyFailure(phase string, status int, message string) string {
	switch {
	case status == http.StatusPaymentRequired:
		return FailurePlanLimit
	case status == http.StatusTooManyRequests:
		return FailureRateLimited
	case status >= 500:
		return FailureAPI5xx
	case status >= 400:
		return FailureAPI4xx
	case strings.Contains(message, "not within"):
		return phase + "-timeout"
	case phase == "build":
		return FailureBuild
	default:
		return FailureOther
	}
}

// EvaluateSLOs names every objective the step breached, each with what was measured and
// the objective.
func EvaluateSLOs(step StepResult, slos SLOs) []string {
	var breaches []string
	if step.Deploys > 0 && step.DeploySuccessRate < slos.MinDeploySuccessRate {
		breaches = append(breaches, fmt.Sprintf("deploy success rate %.3f < %.3f (%d of %d)",
			step.DeploySuccessRate, slos.MinDeploySuccessRate, step.DeploySucceeded, step.Deploys))
	}
	if step.TimeToActive.Count > 0 && step.TimeToActive.P95 > slos.MaxTimeToActiveP95 {
		breaches = append(breaches, fmt.Sprintf("time to ACTIVE p95 %s > %s", step.TimeToActive.P95, slos.MaxTimeToActiveP95))
	}
	if step.Apps > 0 && step.Edge.Requests == 0 {
		return append(breaches, "edge: no request was measured on the running apps")
	}
	if step.Edge.Latency.P95 > slos.MaxEdgeP95 {
		breaches = append(breaches, fmt.Sprintf("edge p95 %s > %s", step.Edge.Latency.P95, slos.MaxEdgeP95))
	}
	if step.Edge.Latency.P99 > slos.MaxEdgeP99 {
		breaches = append(breaches, fmt.Sprintf("edge p99 %s > %s", step.Edge.Latency.P99, slos.MaxEdgeP99))
	}
	if step.Edge.ErrorRate > slos.MaxEdgeErrorRate {
		breaches = append(breaches, fmt.Sprintf("edge error rate %.4f > %.4f", step.Edge.ErrorRate, slos.MaxEdgeErrorRate))
	}
	return breaches
}

// GeneratorSaturated reports whether the load generator dropped more than 1% of what it
// was asked to send. Its latencies then describe the generator as much as the platform.
func GeneratorSaturated(r LoadResult) bool {
	asked := r.Requests + r.Dropped
	return asked > 0 && float64(r.Dropped)/float64(asked) > 0.01
}

// Saturation is the resource that bounded a step.
type Saturation struct {
	Resource string  `json:"resource"`
	Cluster  string  `json:"cluster,omitempty"`
	Ratio    float64 `json:"ratio,omitempty"`
	Detail   string  `json:"detail"`
}

// FindSaturation names what bounded the step, in this order: a refusal by the plan or a
// rate limit; pods a cluster could not schedule; the cluster resource with the highest
// share requested, when it is at threshold or above and the load moved it; the objective
// the step breached. Nil when nothing did.
//
// baseline is the clusters before the first deploy. A resource whose requests are no higher
// than there is full of the platform's own pods, not of the load, and is passed over: on
// preprod the secrets cluster sits at 16 of 17 pod slots from the start (#970). A nil
// baseline passes nothing over.
func FindSaturation(step StepResult, baseline *Sample, threshold float64) *Saturation {
	if n := step.DeployFailures[FailurePlanLimit]; n > 0 {
		return &Saturation{Resource: "plan limit (HTTP 402)", Detail: fmt.Sprintf("%d deploys refused by the plan's limits", n)}
	}
	if n := step.DeployFailures[FailureRateLimited]; n > 0 {
		return &Saturation{Resource: "API rate limit (HTTP 429)", Detail: fmt.Sprintf("%d deploys refused by a rate limit", n)}
	}
	for _, c := range step.Clusters {
		if c.PodsPending > 0 {
			return &Saturation{Resource: "schedulable capacity (pods Pending)", Cluster: c.Name,
				Detail: fmt.Sprintf("%d pods Pending on %s", c.PodsPending, c.Name)}
		}
	}
	before := map[string]ClusterSample{}
	if baseline != nil {
		for _, c := range baseline.Clusters {
			before[c.Name] = c
		}
	}
	var top *Saturation
	consider := func(cluster, resource string, used, allocatable float64, at func(ClusterSample) float64) {
		if allocatable <= 0 {
			return
		}
		if c, ok := before[cluster]; ok && used <= at(c) {
			return
		}
		ratio := math.Round(used/allocatable*1000) / 1000
		if ratio >= threshold && (top == nil || ratio > top.Ratio) {
			top = &Saturation{Resource: resource, Cluster: cluster, Ratio: ratio,
				Detail: fmt.Sprintf("%s requests %.1f%% of its allocatable %s", cluster, ratio*100, resource)}
		}
	}
	for _, c := range step.Clusters {
		consider(c.Name, "CPU", c.CPURequested, c.CPUAllocatable, func(b ClusterSample) float64 { return b.CPURequested })
		consider(c.Name, "memory", c.MemoryRequested, c.MemoryAllocatable, func(b ClusterSample) float64 { return b.MemoryRequested })
		consider(c.Name, "pod slots", float64(c.PodsRunning), float64(c.PodsAllocatable), func(b ClusterSample) float64 { return float64(b.PodsRunning) })
	}
	if top != nil {
		return top
	}
	for _, breach := range step.Breaches {
		resource := ""
		switch {
		case strings.HasPrefix(breach, "deploy success"):
			resource = "deploy pipeline (failed deploys)"
		case strings.HasPrefix(breach, "time to ACTIVE"):
			resource = "deploy pipeline (time to ACTIVE)"
		case strings.HasPrefix(breach, "edge p"):
			resource = "edge latency"
		case strings.HasPrefix(breach, "edge error"):
			resource = "edge errors"
		default:
			resource = "edge (no request measured)"
		}
		return &Saturation{Resource: resource, Detail: breach}
	}
	return nil
}
