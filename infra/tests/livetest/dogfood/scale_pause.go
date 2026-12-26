// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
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
	// MinReplicas is spec.minReplicaCount; KEDA reads a missing one as 0.
	MinReplicas int
	// InterceptorRoute is the InterceptorRoute its HTTP trigger (external-push, with an
	// interceptorRoute in its metadata) counts the requests of, or empty when it has none.
	InterceptorRoute string
}

func (c ScaleChain) String() string {
	pause := "without " + PausedReplicasAnnotation
	if c.Paused {
		pause = fmt.Sprintf("with %s=%q", PausedReplicasAnnotation, c.PausedReplicas)
	}
	route := "no HTTP trigger"
	if c.InterceptorRoute != "" {
		route = "an HTTP trigger on InterceptorRoute " + c.InterceptorRoute
	}
	return fmt.Sprintf("ScaledObject %s %s, minReplicaCount %d, %s", c.Name, pause, c.MinReplicas, route)
}

// httpTriggerType is the type of the trigger through which the HTTP add-on's scaler counts the
// requests of an InterceptorRoute (api/internal/manifests/renderer_deployment.go).
const httpTriggerType = "external-push"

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
				MinReplicaCount int `json:"minReplicaCount"`
				Triggers        []struct {
					Type     string            `json:"type"`
					Metadata map[string]string `json:"metadata"`
				} `json:"triggers"`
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
		chain := ScaleChain{Name: item.Metadata.Name, UID: item.Metadata.UID, PausedReplicas: value, Paused: paused, MinReplicas: item.Spec.MinReplicaCount}
		for _, trigger := range item.Spec.Triggers {
			if trigger.Type == httpTriggerType && trigger.Metadata["interceptorRoute"] != "" {
				chain.InterceptorRoute = trigger.Metadata["interceptorRoute"]
			}
		}
		targeting = append(targeting, chain)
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

// InterceptorRoutes lists the names of the InterceptorRoutes of the workload's namespace.
func InterceptorRoutes(ctx context.Context, kubectl Kubectl, w Workload) ([]string, error) {
	out, err := kubectl(ctx, "--context", w.Cell, "-n", w.Namespace, "get", "interceptorroutes.http.keda.sh", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the InterceptorRoutes of %s on %s: %w", w.Namespace, w.Cell, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("the InterceptorRoutes of %s on %s are not JSON: %w", w.Namespace, w.Cell, err)
	}
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.Metadata.Name)
	}
	sort.Strings(names)
	return names, nil
}

// SwitchedToHTTPAtZero reports whether the whole switch of a workload to HTTP at zero is on the
// cell: its canonical ScaledObject, not paused, with a minimum of 0 and an HTTP trigger, and the
// InterceptorRoute that trigger names among routes.
func SwitchedToHTTPAtZero(chain ScaleChain, found bool, routes []string) (bool, string) {
	state := fmt.Sprintf("InterceptorRoutes %v", routes)
	if !found {
		return false, "no ScaledObject targets the Deployment; " + state
	}
	state = chain.String() + "; " + state
	if chain.Paused || chain.MinReplicas != 0 {
		return false, state
	}
	for _, route := range routes {
		if route == chain.InterceptorRoute {
			return true, state
		}
	}
	return false, state
}

// barrierNamespace is the cell's platform namespace, where the operator keeps the barrier record
// of each environment (operators/cmd/cell-operator/config.go, --platform-namespace).
const barrierNamespace = "loop-runtime-system"

// errReadAfterConfirm is the verdict on a read made once the revision was confirmed: what the
// cell holds then may have come from the pass after the Confirm, so it proves nothing about the
// candidate.
var errReadAfterConfirm = errors.New("read after Confirm, cannot prove pre-Confirm content")

// ReleaseEnvironmentUID reads the environment UID the EnvironmentRelease of namespace names
// (spec.identity.environmentUID): the key of the environment's barrier record.
func ReleaseEnvironmentUID(ctx context.Context, kubectl Kubectl, cell, namespace string) (string, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "environmentreleases.runtime.getloopscale.com", cellReleaseName, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("read the EnvironmentRelease of %s on %s: %w", namespace, cell, err)
	}
	var release struct {
		Spec struct {
			Identity struct {
				EnvironmentUID string `json:"environmentUID"`
			} `json:"identity"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(out), &release); err != nil {
		return "", fmt.Errorf("the EnvironmentRelease of %s on %s is not JSON: %w", namespace, cell, err)
	}
	if release.Spec.Identity.EnvironmentUID == "" {
		return "", fmt.Errorf("the EnvironmentRelease of %s on %s names no environment UID", namespace, cell)
	}
	return release.Spec.Identity.EnvironmentUID, nil
}

// DeliveryRoots is what the barrier record of an environment says of its revisions
// (operators/internal/roots, Record): the one the core confirmed and the one being prepared.
type DeliveryRoots struct {
	Confirmed int64
	Candidate int64
}

// ReadDeliveryRoots reads the roots of the barrier record of environmentUID on cell: the
// ConfigMap barrier-<uid> of barrierNamespace, key roots (operators/internal/barrier.Name).
func ReadDeliveryRoots(ctx context.Context, kubectl Kubectl, cell, environmentUID string) (DeliveryRoots, error) {
	name := "barrier-" + environmentUID
	out, err := kubectl(ctx, "--context", cell, "-n", barrierNamespace, "get", "configmap", name, "-o", "json")
	if err != nil {
		return DeliveryRoots{}, fmt.Errorf("read the barrier record %s on %s: %w", name, cell, err)
	}
	var record struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &record); err != nil {
		return DeliveryRoots{}, fmt.Errorf("the barrier record %s on %s is not JSON: %w", name, cell, err)
	}
	raw, ok := record.Data["roots"]
	if !ok {
		return DeliveryRoots{}, fmt.Errorf("the barrier record %s on %s holds no roots", name, cell)
	}
	var roots DeliveryRoots
	if err := json.Unmarshal([]byte(raw), &struct {
		Confirmed *int64 `json:"confirmed"`
		Candidate *int64 `json:"candidate"`
	}{&roots.Confirmed, &roots.Candidate}); err != nil {
		return DeliveryRoots{}, fmt.Errorf("the roots of the barrier record %s on %s are not JSON: %w", name, cell, err)
	}
	return roots, nil
}

// BeforeConfirm judges whether reads made before a read of the roots record were made before
// revision was confirmed: the record must name revision as its candidate with an older
// confirmed revision. Confirmed only grows, so a record read last that does not yet name
// revision confirmed proves every read before it came first. A record that already names it
// confirmed is errReadAfterConfirm.
func BeforeConfirm(revision int64, roots DeliveryRoots) error {
	if roots.Confirmed >= revision {
		return fmt.Errorf("%w: the barrier record names revision %d confirmed, at or past revision %d", errReadAfterConfirm, roots.Confirmed, revision)
	}
	if roots.Candidate != revision {
		return fmt.Errorf("the barrier record names candidate %d and confirmed %d, not revision %d as its candidate", roots.Candidate, roots.Confirmed, revision)
	}
	return nil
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

// PausedRouteAnswer is what one request to a paused app's URL got back.
type PausedRouteAnswer struct {
	Status     int
	RetryAfter string
	State      string
	// Problem is the transport error, when no answer came.
	Problem string
}

func (a PausedRouteAnswer) String() string {
	if a.Problem != "" {
		return "no answer: " + a.Problem
	}
	return fmt.Sprintf("HTTP %d, Retry-After %q, %s %q", a.Status, a.RetryAfter, PausedStateHeader, a.State)
}

// PausedStateHeader is the header a paused app's URL names its state in.
const PausedStateHeader = "X-Loopscale-State"

// AskPausedRoute sends one GET to target, given timeout, and keeps what a paused route must say.
func AskPausedRoute(ctx context.Context, client *http.Client, target string, timeout time.Duration) PausedRouteAnswer {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return PausedRouteAnswer{Problem: err.Error()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return PausedRouteAnswer{Problem: err.Error()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return PausedRouteAnswer{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After"), State: resp.Header.Get(PausedStateHeader)}
}

// JudgePausedAnswer accepts only what a paused app's URL answers: 503, a Retry-After of whole
// seconds or an HTTP date, and X-Loopscale-State: paused.
func JudgePausedAnswer(a PausedRouteAnswer) error {
	if a.Problem != "" || a.Status != http.StatusServiceUnavailable {
		return fmt.Errorf("the paused URL answered %s, want HTTP 503", a)
	}
	if !validRetryAfter(a.RetryAfter) {
		return fmt.Errorf("the paused URL answered %s, want a Retry-After of seconds or an HTTP date", a)
	}
	if a.State != "paused" {
		return fmt.Errorf("the paused URL answered %s, want %s: paused", a, PausedStateHeader)
	}
	return nil
}

// validRetryAfter is a Retry-After of whole seconds or an HTTP date (RFC 9110, 10.2.3).
func validRetryAfter(value string) bool {
	if value == "" {
		return false
	}
	if _, err := strconv.ParseUint(value, 10, 32); err == nil {
		return true
	}
	_, err := http.ParseTime(value)
	return err == nil
}

// HoldAtZero watches a paused workload for the whole of hold: every interval it requests the
// app's URL through ask and reads the workload through read. It fails at once when a read fails,
// when the workload asks for a replica or has a pod, or when an answer is not the paused one
// (JudgePausedAnswer). It returns every answer, in order.
func HoldAtZero(ctx context.Context, step string, hold, interval time.Duration,
	read func(context.Context) (WorkloadScale, error), ask func(context.Context) PausedRouteAnswer) ([]PausedRouteAnswer, error) {
	end := time.Now().Add(hold)
	var answers []PausedRouteAnswer
	for {
		answer := ask(ctx)
		answers = append(answers, answer)
		if err := JudgePausedAnswer(answer); err != nil {
			return answers, fmt.Errorf("%s: request %d: %w", step, len(answers), err)
		}
		scale, err := read(ctx)
		if err != nil {
			return answers, fmt.Errorf("%s: %w", step, err)
		}
		if scale.Desired != 0 || len(scale.Pods) != 0 {
			return answers, fmt.Errorf("%s: the paused app woke after %d requests: %s", step, len(answers), scale)
		}
		if !time.Now().Before(end) {
			return answers, nil
		}
		select {
		case <-ctx.Done():
			return answers, fmt.Errorf("%s: the journey's time ran out %s before the end of the %s hold", step, time.Until(end).Round(time.Second), hold)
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

// PauseAnswer is the API's answer to a pause or a resume: the operation it queued.
type PauseAnswer struct {
	OperationID string `json:"operation_id"`
	Environment string `json:"environment"`
	Status      string `json:"status"`
}

// PauseEnvironment asks for the pause of an environment under idempotencyKey: the same key
// asks for the same pause.
func (e *Engine) PauseEnvironment(ctx context.Context, project, environment, idempotencyKey string) (PauseAnswer, error) {
	return e.pauseOperation(ctx, project, "pause", environment, idempotencyKey)
}

// ResumeEnvironment asks for the resume of a paused environment.
func (e *Engine) ResumeEnvironment(ctx context.Context, project, environment string) (PauseAnswer, error) {
	return e.pauseOperation(ctx, project, "resume", environment, idempotencyKey()["Idempotency-Key"])
}

// pauseOperation posts a pause or a resume and reads the operation the API queued: 202 with
// the operation of this environment, nothing else.
func (e *Engine) pauseOperation(ctx context.Context, project, action, environment, key string) (PauseAnswer, error) {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/" + action
	raw, err := json.Marshal(map[string]string{"environment": environment})
	if err != nil {
		return PauseAnswer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+path, bytes.NewReader(raw))
	if err != nil {
		return PauseAnswer{}, fmt.Errorf("build POST %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Idempotency-Key", key)
	resp, err := e.client.Do(req)
	if err != nil {
		return PauseAnswer{}, fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return PauseAnswer{}, fmt.Errorf("POST %s: read the answer: %w", path, err)
	}
	if resp.StatusCode != http.StatusAccepted {
		return PauseAnswer{}, &EngineRefusal{Method: http.MethodPost, Path: path, Status: resp.StatusCode, Body: truncate(string(body), 400)}
	}
	var answer PauseAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return PauseAnswer{}, fmt.Errorf("POST %s: the answer is not JSON: %w", path, err)
	}
	if answer.OperationID == "" || answer.Environment != environment {
		return PauseAnswer{}, fmt.Errorf("POST %s answered 202 without the operation of %s: %s", path, environment, truncate(string(body), 400))
	}
	return answer, nil
}

// IsConflict reports whether err is the API's 409.
func IsConflict(err error) bool {
	var refusal *EngineRefusal
	return errors.As(err, &refusal) && refusal.Status == http.StatusConflict
}

// EnvironmentPause is what GET /api/v1/environments says of one environment's pause.
type EnvironmentPause struct {
	Paused bool
	// States is the state of each component, by name.
	States map[string]string
}

// EnvironmentPauseState reads the pause of project's environment from GET /api/v1/environments.
func (e *Engine) EnvironmentPauseState(ctx context.Context, project, environment string) (EnvironmentPause, error) {
	path := "/api/v1/environments?project=" + url.QueryEscape(project)
	var listed []struct {
		Name       string `json:"name"`
		Project    string `json:"project"`
		Paused     *bool  `json:"paused"`
		Components []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"components"`
	}
	if err := e.json(ctx, http.MethodGet, path, nil, nil, &listed); err != nil {
		return EnvironmentPause{}, err
	}
	for _, item := range listed {
		if item.Name != environment || item.Project != project {
			continue
		}
		if item.Paused == nil {
			return EnvironmentPause{}, fmt.Errorf("GET %s lists %s/%s without paused", path, project, environment)
		}
		if len(item.Components) == 0 {
			return EnvironmentPause{}, fmt.Errorf("GET %s lists %s/%s without components", path, project, environment)
		}
		pause := EnvironmentPause{Paused: *item.Paused, States: map[string]string{}}
		for _, c := range item.Components {
			if c.Name == "" || c.State == "" {
				return EnvironmentPause{}, fmt.Errorf("GET %s lists a component of %s/%s without a name or a state", path, project, environment)
			}
			if !componentStates[c.State] {
				return EnvironmentPause{}, fmt.Errorf("GET %s lists the component %s of %s/%s in state %q, which is none of Ready, Progressing, Stalled, Unknown or Paused", path, c.Name, project, environment, c.State)
			}
			pause.States[c.Name] = c.State
		}
		return pause, nil
	}
	return EnvironmentPause{}, fmt.Errorf("GET %s does not list %s/%s", path, project, environment)
}

// componentStates are the states the API gives a component of an environment.
var componentStates = map[string]bool{"Ready": true, "Progressing": true, "Stalled": true, "Unknown": true, "Paused": true}

// AllPaused reports whether the API lists the environment paused with every component Paused.
func AllPaused(p EnvironmentPause) (bool, string) {
	state := fmt.Sprintf("paused %v, components %v", p.Paused, p.States)
	if !p.Paused || len(p.States) == 0 {
		return false, state
	}
	for _, s := range p.States {
		if s != "Paused" {
			return false, state
		}
	}
	return true, state
}
