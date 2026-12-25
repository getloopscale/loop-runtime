// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// The scale, pause and resume journey reads what the cell runs of one app and what its public
// URL answers. These are its reads and its verdicts; the journey itself is
// journey_scale_pause_resume_live_test.go.

// PausedReplicasAnnotation is the annotation KEDA reads on a ScaledObject to hold its target at a
// fixed count: a pause is that annotation at "0" on the workload's canonical ScaledObject
// (operators/internal/scalebounds/admission.go).
const PausedReplicasAnnotation = "autoscaling.keda.sh/paused-replicas"

// The labels the renderer puts on every object of an app (api/internal/manifests/renderer_helpers.go)
// that name its tenant and its app.
const (
	workloadTenantLabel  = "runtime.getloopscale.com/tenant"
	workloadAppNameLabel = "runtime.getloopscale.com/app-name"
)

// Workload is the Deployment of one app on one cell.
type Workload struct {
	Cell      string
	Namespace string
	Name      string
	UID       string
}

// TenantDeployment finds the one Deployment of app among the tenant's objects on cell, in any
// namespace, so the journey never derives the namespace of the delivery path itself.
func TenantDeployment(ctx context.Context, kubectl Kubectl, cell, tenantID, app string) (Workload, error) {
	return Workload{}, nil
}

// WorkloadScale is what the cell runs of a workload at one moment.
type WorkloadScale struct {
	UID string
	// Desired is the Deployment's spec.replicas, the count its scale chain asked for.
	Desired int
	// Ready is the Deployment's status.readyReplicas.
	Ready int
	// Pods are the names of the pods its selector matches, terminating ones included: a pause
	// is zero pods, not zero ready pods.
	Pods []string
	// Terminating counts the pods among Pods that have a deletion timestamp.
	Terminating int
}

// ReadWorkloadScale reads the Deployment and the pods its selector matches.
func ReadWorkloadScale(ctx context.Context, kubectl Kubectl, w Workload) (WorkloadScale, error) {
	return WorkloadScale{}, nil
}

// ScaleChain is the canonical ScaledObject of a workload: the one whose scaleTargetRef names it.
type ScaleChain struct {
	Name string
	UID  string
	// PausedReplicas is the value of PausedReplicasAnnotation; Paused says it is set at all.
	PausedReplicas string
	Paused         bool
}

// CanonicalScaledObject reads the ScaledObject of the workload's namespace that targets it.
// found is false when none does; two that do are an error, since a workload has one scale chain.
func CanonicalScaledObject(ctx context.Context, kubectl Kubectl, w Workload) (chain ScaleChain, found bool, err error) {
	return ScaleChain{}, false, nil
}

// ServingAt reports whether the workload runs exactly replicas ready pods, none terminating.
func ServingAt(scale WorkloadScale, replicas int) (bool, string) {
	return false, ""
}

// PausedAtZero reports whether a pause holds: the canonical ScaledObject carries the annotation
// at "0", the Deployment asks for no replica and no pod exists.
func PausedAtZero(scale WorkloadScale, chain ScaleChain, found bool) (bool, string) {
	return false, ""
}

// ResumedAt reports whether a resume holds: no pause annotation on the canonical ScaledObject
// and the workload serving at replicas.
func ResumedAt(scale WorkloadScale, chain ScaleChain, found bool, replicas int) (bool, string) {
	return false, ""
}

// IdleAtZero reports whether an app scaled to zero is idle and wakeable: its canonical
// ScaledObject exists without the pause annotation, and the workload has no replica and no pod.
func IdleAtZero(scale WorkloadScale, chain ScaleChain, found bool) (bool, string) {
	return false, ""
}

// HoldAtZero watches a paused workload for the whole of hold: every interval it requests the
// app's URL through poke and reads the workload through read. It fails at once when a read
// fails, when the workload asks for a replica or has a pod, or when the URL answers 2xx, which
// only a running app could. It returns the statuses the URL answered, one per poke.
func HoldAtZero(ctx context.Context, step string, hold, interval time.Duration,
	read func(context.Context) (WorkloadScale, error), poke func(context.Context) (int, error)) ([]int, error) {
	return nil, nil
}

// FirstRequest sends one GET to target and waits for it at most deadline: an app at zero wakes
// on the first request, so nothing here retries.
func FirstRequest(ctx context.Context, client *http.Client, target string, deadline time.Duration) (int, []byte, error) {
	return 0, nil, nil
}

// PodsThatLogged returns the pods, among pods, whose log holds marker.
func PodsThatLogged(ctx context.Context, kubectl Kubectl, w Workload, pods []string, marker string) ([]string, error) {
	return nil, fmt.Errorf("not written")
}
