// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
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

func (w Workload) String() string { return w.Cell + ":" + w.Namespace + "/" + w.Name }

// TenantDeployment finds the one Deployment of app among the tenant's objects on cell, in any
// namespace, so the journey never derives the namespace of the delivery path itself.
func TenantDeployment(ctx context.Context, kubectl Kubectl, cell, tenantID, app string) (Workload, error) {
	selector := workloadTenantLabel + "=" + tenantID + "," + workloadAppNameLabel + "=" + app
	out, err := kubectl(ctx, "--context", cell, "get", "deployments.apps", "-A", "-l", selector, "-o", "json")
	if err != nil {
		return Workload{}, fmt.Errorf("list the Deployments of app %s of tenant %s on %s: %w", app, tenantID, cell, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
				UID       string `json:"uid"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return Workload{}, fmt.Errorf("the Deployments of app %s on %s are not JSON: %w", app, cell, err)
	}
	switch len(list.Items) {
	case 0:
		return Workload{}, fmt.Errorf("no Deployment on %s carries %s", cell, selector)
	case 1:
		m := list.Items[0].Metadata
		return Workload{Cell: cell, Namespace: m.Namespace, Name: m.Name, UID: m.UID}, nil
	}
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.Metadata.Namespace+"/"+item.Metadata.Name)
	}
	sort.Strings(names)
	return Workload{}, fmt.Errorf("%d Deployments on %s carry %s, want one: %s", len(names), cell, selector, strings.Join(names, ", "))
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

func (s WorkloadScale) String() string {
	return fmt.Sprintf("spec.replicas %d, ready %d, pods %v (%d terminating)", s.Desired, s.Ready, s.Pods, s.Terminating)
}

// ReadWorkloadScale reads the Deployment and the pods its selector matches.
func ReadWorkloadScale(ctx context.Context, kubectl Kubectl, w Workload) (WorkloadScale, error) {
	out, err := kubectl(ctx, "--context", w.Cell, "-n", w.Namespace, "get", "deployments.apps", w.Name, "-o", "json")
	if err != nil {
		return WorkloadScale{}, fmt.Errorf("read the Deployment %s: %w", w, err)
	}
	var deployment struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			Replicas *int `json:"replicas"`
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
		} `json:"spec"`
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &deployment); err != nil {
		return WorkloadScale{}, fmt.Errorf("the Deployment %s is not JSON: %w", w, err)
	}
	if deployment.Spec.Replicas == nil {
		return WorkloadScale{}, fmt.Errorf("the Deployment %s has no spec.replicas", w)
	}
	if len(deployment.Spec.Selector.MatchLabels) == 0 {
		return WorkloadScale{}, fmt.Errorf("the Deployment %s selects its pods by no label", w)
	}
	keys := make([]string, 0, len(deployment.Spec.Selector.MatchLabels))
	for key := range deployment.Spec.Selector.MatchLabels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	terms := make([]string, 0, len(keys))
	for _, key := range keys {
		terms = append(terms, key+"="+deployment.Spec.Selector.MatchLabels[key])
	}
	out, err = kubectl(ctx, "--context", w.Cell, "-n", w.Namespace, "get", "pods", "-l", strings.Join(terms, ","), "-o", "json")
	if err != nil {
		return WorkloadScale{}, fmt.Errorf("list the pods of the Deployment %s: %w", w, err)
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &pods); err != nil {
		return WorkloadScale{}, fmt.Errorf("the pods of the Deployment %s are not JSON: %w", w, err)
	}
	scale := WorkloadScale{
		UID: deployment.Metadata.UID, Desired: *deployment.Spec.Replicas, Ready: deployment.Status.ReadyReplicas,
		Pods: make([]string, 0, len(pods.Items)),
	}
	for _, pod := range pods.Items {
		scale.Pods = append(scale.Pods, pod.Metadata.Name)
		if pod.Metadata.DeletionTimestamp != nil {
			scale.Terminating++
		}
	}
	sort.Strings(scale.Pods)
	return scale, nil
}

// ScaleChain is the canonical ScaledObject of a workload: the one whose scaleTargetRef names it.
type ScaleChain struct {
	Name string
	UID  string
	// PausedReplicas is the value of PausedReplicasAnnotation; Paused says it is set at all.
	PausedReplicas string
	Paused         bool
}

func (c ScaleChain) String() string {
	if !c.Paused {
		return "ScaledObject " + c.Name + " without " + PausedReplicasAnnotation
	}
	return fmt.Sprintf("ScaledObject %s with %s=%q", c.Name, PausedReplicasAnnotation, c.PausedReplicas)
}

// CanonicalScaledObject reads the ScaledObject of the workload's namespace that targets it.
// found is false when none does; two that do are an error, since a workload has one scale chain.
func CanonicalScaledObject(ctx context.Context, kubectl Kubectl, w Workload) (chain ScaleChain, found bool, err error) {
	out, err := kubectl(ctx, "--context", w.Cell, "-n", w.Namespace, "get", "scaledobjects.keda.sh", "-o", "json")
	if err != nil {
		return ScaleChain{}, false, fmt.Errorf("list the ScaledObjects of %s on %s: %w", w.Namespace, w.Cell, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				UID         string            `json:"uid"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				ScaleTargetRef struct {
					Name string `json:"name"`
				} `json:"scaleTargetRef"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return ScaleChain{}, false, fmt.Errorf("the ScaledObjects of %s on %s are not JSON: %w", w.Namespace, w.Cell, err)
	}
	var targeting []ScaleChain
	for _, item := range list.Items {
		if item.Spec.ScaleTargetRef.Name != w.Name {
			continue
		}
		value, paused := item.Metadata.Annotations[PausedReplicasAnnotation]
		targeting = append(targeting, ScaleChain{Name: item.Metadata.Name, UID: item.Metadata.UID, PausedReplicas: value, Paused: paused})
	}
	switch len(targeting) {
	case 0:
		return ScaleChain{}, false, nil
	case 1:
		return targeting[0], true, nil
	}
	names := make([]string, 0, len(targeting))
	for _, c := range targeting {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	return ScaleChain{}, false, fmt.Errorf("%d ScaledObjects target the Deployment %s, want one scale chain: %s", len(names), w, strings.Join(names, ", "))
}

// ServingAt reports whether the workload runs exactly replicas ready pods, none terminating.
func ServingAt(scale WorkloadScale, replicas int) (bool, string) {
	ok := scale.Desired == replicas && scale.Ready == replicas && len(scale.Pods) == replicas && scale.Terminating == 0
	return ok, fmt.Sprintf("want %d ready pods and no other; %s", replicas, scale)
}

// PausedAtZero reports whether a pause holds: the canonical ScaledObject carries the annotation
// at "0", the Deployment asks for no replica and no pod exists.
func PausedAtZero(scale WorkloadScale, chain ScaleChain, found bool) (bool, string) {
	if !found {
		return false, "no ScaledObject targets the Deployment; " + scale.String()
	}
	ok := chain.Paused && chain.PausedReplicas == "0" && scale.Desired == 0 && len(scale.Pods) == 0
	return ok, chain.String() + "; " + scale.String()
}

// ResumedAt reports whether a resume holds: no pause annotation on the canonical ScaledObject
// and the workload serving at replicas.
func ResumedAt(scale WorkloadScale, chain ScaleChain, found bool, replicas int) (bool, string) {
	serving, state := ServingAt(scale, replicas)
	if found {
		state = chain.String() + "; " + state
	}
	return serving && !(found && chain.Paused), state
}

// IdleAtZero reports whether an app scaled to zero is idle and wakeable: its canonical
// ScaledObject exists without the pause annotation, and the workload has no replica and no pod.
func IdleAtZero(scale WorkloadScale, chain ScaleChain, found bool) (bool, string) {
	if !found {
		return false, "no ScaledObject targets the Deployment, so nothing wakes it; " + scale.String()
	}
	ok := !chain.Paused && scale.Desired == 0 && len(scale.Pods) == 0
	return ok, chain.String() + "; " + scale.String()
}

// HoldAtZero watches a paused workload for the whole of hold: every interval it requests the
// app's URL through poke and reads the workload through read. It fails at once when a read
// fails, when the workload asks for a replica or has a pod, or when the URL answers 2xx, which
// only a running app could. It returns the statuses the URL answered, one per poke.
func HoldAtZero(ctx context.Context, step string, hold, interval time.Duration,
	read func(context.Context) (WorkloadScale, error), poke func(context.Context) (int, error)) ([]int, error) {
	end := time.Now().Add(hold)
	var statuses []int
	for {
		status, err := poke(ctx)
		if err != nil {
			return statuses, fmt.Errorf("%s: request the paused URL: %w", step, err)
		}
		statuses = append(statuses, status)
		if status >= 200 && status < 300 {
			return statuses, fmt.Errorf("%s: the paused URL answered HTTP %d, which only a running app answers", step, status)
		}
		scale, err := read(ctx)
		if err != nil {
			return statuses, fmt.Errorf("%s: %w", step, err)
		}
		if scale.Desired != 0 || len(scale.Pods) != 0 {
			return statuses, fmt.Errorf("%s: the paused app woke after %d requests: %s", step, len(statuses), scale)
		}
		if !time.Now().Before(end) {
			return statuses, nil
		}
		select {
		case <-ctx.Done():
			return statuses, fmt.Errorf("%s: the journey's time ran out %s before the end of the %s hold", step, time.Until(end).Round(time.Second), hold)
		case <-time.After(interval):
		}
	}
}

// FirstRequest sends one GET to target and waits for it at most deadline: an app at zero wakes
// on the first request, so nothing here retries.
func FirstRequest(ctx context.Context, client *http.Client, target string, deadline time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	status, body, err := getApp(ctx, client, target)
	if err != nil {
		return 0, nil, fmt.Errorf("the first request to %s, within %s: %w", target, deadline, err)
	}
	return status, body, nil
}

// PodsThatLogged returns the pods, among pods, whose log holds marker.
func PodsThatLogged(ctx context.Context, kubectl Kubectl, w Workload, pods []string, marker string) ([]string, error) {
	var logged []string
	for _, pod := range pods {
		out, err := kubectl(ctx, "--context", w.Cell, "-n", w.Namespace, "logs", "pod/"+pod, "--all-containers")
		if err != nil {
			return nil, fmt.Errorf("read the log of pod %s of %s: %w", pod, w, err)
		}
		if strings.Contains(out, marker) {
			logged = append(logged, pod)
		}
	}
	return logged, nil
}

// ScalingState is what the API's status says of an environment's scale: the config it persisted
// and the release it serves.
type ScalingState struct {
	ActiveReleaseID string
	Replicas        int
	Min             int
	Max             int
	ScaledToZero    bool
}

func (s ScalingState) String() string {
	return fmt.Sprintf("release %s, replicas %d, min %d, max %d, scaled_to_zero %v", s.ActiveReleaseID, s.Replicas, s.Min, s.Max, s.ScaledToZero)
}

// Scaling reads the scale config and the active release from the status of an environment. A
// status with neither is an error: the journey compares both after every change.
func (e *Engine) Scaling(ctx context.Context, project, environment string) (ScalingState, error) {
	var status struct {
		ActiveRelease *struct {
			ID string `json:"id"`
		} `json:"active_release"`
		Scaling *struct {
			Replicas     int  `json:"replicas"`
			Min          int  `json:"min"`
			Max          int  `json:"max"`
			ScaledToZero bool `json:"scaled_to_zero"`
		} `json:"scaling"`
	}
	path := "/api/v1/projects/" + url.PathEscape(project) + "/status?env=" + url.QueryEscape(environment)
	if err := e.json(ctx, http.MethodGet, path, nil, nil, &status); err != nil {
		return ScalingState{}, err
	}
	if status.ActiveRelease == nil || status.ActiveRelease.ID == "" {
		return ScalingState{}, fmt.Errorf("GET %s answered no active release", path)
	}
	if status.Scaling == nil {
		return ScalingState{}, fmt.Errorf("GET %s answered no scaling", path)
	}
	return ScalingState{
		ActiveReleaseID: status.ActiveRelease.ID, Replicas: status.Scaling.Replicas,
		Min: status.Scaling.Min, Max: status.Scaling.Max, ScaledToZero: status.Scaling.ScaledToZero,
	}, nil
}

// ScaleToZero puts an app on autoscaling from zero to maxReplicas: HTTP at zero for a server.
func (e *Engine) ScaleToZero(ctx context.Context, project, environment, app string, maxReplicas int) error {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/scale"
	body := map[string]any{"environment": environment, "app": app, "min": 0, "max": maxReplicas}
	return e.json(ctx, http.MethodPost, path, idempotencyKey(), body, nil)
}

// MissingCapability is a step of a journey that develop cannot do yet. The journey calls it as
// it will call the real step, fails there, and says what it waits on.
type MissingCapability struct {
	Step     string
	Question string
}

func (m *MissingCapability) Error() string {
	return fmt.Sprintf("%s: develop has no way to do this yet; open question: %s", m.Step, m.Question)
}

// PauseEnvironment pauses every app of an environment.
func (e *Engine) PauseEnvironment(ctx context.Context, project, environment string) error {
	return &MissingCapability{
		Step:     "pause " + project + "/" + environment,
		Question: "which route pauses an environment (or one app), what it answers, and which status field reports Paused",
	}
}

// ResumeEnvironment resumes a paused environment at the scale persisted before the pause.
func (e *Engine) ResumeEnvironment(ctx context.Context, project, environment string) error {
	return &MissingCapability{
		Step:     "resume " + project + "/" + environment,
		Question: "which route resumes a paused environment and what it answers",
	}
}

// PutTeamOnPlanForScale puts the journey's own team on a plan that allows 3 replicas and min 0;
// the starter plan of a new account allows 2 replicas and refuses scale to zero.
func (e *Engine) PutTeamOnPlanForScale(ctx context.Context, tenantID string) error {
	return &MissingCapability{
		Step:     "put team " + tenantID + " on a plan with 3 replicas and scale to zero",
		Question: "should a journey's own team reach Pro through the Stripe test mode path of J-13, made a shared helper, or through an admin route that sets a plan",
	}
}
