// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The building blocks of the cell operator rollback journey
// (journey_cell_operator_rollback_live_test.go): a versioned probe app, a probe that asks a
// route for its version the whole time a change runs, the judgement of what it saw, and what
// the cell says about the environment's release and the app's pods. Nothing here is tied to
// Ginkgo, so cell_operator_rollback_test.go covers it without staging.

const (
	// probeVersionFile is the file the probe app answers on GET /version
	// (fixtures/env-probe/server.js). The journey adds it to the bundle, so each version is
	// another source, another build and another image.
	probeVersionFile = "version.txt"

	// appNameLabel is the label of an app's pods that names the app, in every snapshot the API
	// renders (api/internal/manifests/testdata/cell-snapshot).
	appNameLabel = "runtime.getloopscale.com/app-name"
	// cellReleaseName is the name of the one EnvironmentRelease of an environment, in its app
	// namespace (operators/internal/deliveryagent.ReleaseName).
	cellReleaseName = "release"
)

// VersionedProbeAppBundle is the probe app's bundle for project with version in
// probeVersionFile: the app answers it on GET /version.
func VersionedProbeAppBundle(project, version string) ([]byte, error) {
	if strings.TrimSpace(version) == "" {
		return nil, errors.New("a versioned probe app needs a version")
	}
	return probeBundle(project, map[string][]byte{probeVersionFile: []byte(version)})
}

// RouteSample is one request of a RouteWatch: when it was sent, and what came back.
type RouteSample struct {
	At      time.Time
	Status  int
	Version string
	// Problem is why the answer said no version: a transport error, a body that is not the
	// probe app's, or nothing when the request was answered with a version.
	Problem string
}

// RouteWatch asks an app for GET /version every interval from WatchRoute until Stop, as a
// visitor would, and keeps every answer. Requests go one after another, so a slow answer
// delays the next one and never overlaps it.
type RouteWatch struct {
	mu      sync.Mutex
	samples []RouteSample
	cancel  context.CancelFunc
	done    chan struct{}
}

// WatchRoute starts a RouteWatch of appURL. Each request is given requestTimeout.
func WatchRoute(ctx context.Context, client *http.Client, appURL string, interval, requestTimeout time.Duration) *RouteWatch {
	ctx, cancel := context.WithCancel(ctx)
	w := &RouteWatch{cancel: cancel, done: make(chan struct{})}
	target := strings.TrimRight(appURL, "/") + "/version"
	go func() {
		defer close(w.done)
		for {
			s := askVersion(ctx, client, target, requestTimeout)
			if ctx.Err() != nil {
				return // a request cut by Stop says nothing about the route
			}
			w.mu.Lock()
			w.samples = append(w.samples, s)
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	return w
}

// askVersion sends one GET /version and reads the version the probe app answered.
func askVersion(ctx context.Context, client *http.Client, target string, timeout time.Duration) RouteSample {
	s := RouteSample{At: time.Now()}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		s.Problem = err.Error()
		return s
	}
	resp, err := client.Do(req)
	if err != nil {
		s.Problem = err.Error()
		return s
	}
	defer resp.Body.Close()
	s.Status = resp.StatusCode
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		s.Problem = "read the answer: " + err.Error()
		return s
	}
	var answer struct {
		Version *string `json:"version"`
	}
	if json.Unmarshal(raw, &answer) != nil || answer.Version == nil || *answer.Version == "" {
		s.Problem = "the answer names no version: " + truncate(string(raw), 120)
		return s
	}
	s.Version = *answer.Version
	return s
}

// Samples returns the samples kept so far, while the watch goes on.
func (w *RouteWatch) Samples() []RouteSample {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]RouteSample(nil), w.samples...)
}

// Stop ends the watch, waits for the request in flight, and returns every sample in the
// order the requests were sent. Calling it again returns the same samples.
func (w *RouteWatch) Stop() []RouteSample {
	w.cancel()
	<-w.done
	return w.Samples()
}

// JudgeRouteSwitch judges what a route answered while it moved from serving version from to
// serving version to, the journey having seen the API report the change done at switchedAt.
// Every request must have been answered 200 with one of the two versions: an error, any other
// status (a 5xx above all) or another version fails. The first answer must be from, so the
// watch covered the change. No window follows switchedAt: an answer from from to a request
// sent after it fails, and at least one request sent after it must be answered by to. With
// from equal to to it judges a route that must keep serving one version, from the first
// sample on.
func JudgeRouteSwitch(samples []RouteSample, from, to string, switchedAt time.Time) error {
	if len(samples) == 0 {
		return errors.New("the route was never asked")
	}
	type finding struct {
		count int
		first RouteSample
	}
	findings := map[string]*finding{}
	var order []string
	note := func(kind string, s RouteSample) {
		f, ok := findings[kind]
		if !ok {
			f = &finding{first: s}
			findings[kind] = f
			order = append(order, kind)
		}
		f.count++
	}
	failed, servedTo := 0, false
	for _, s := range samples {
		bad := true
		switch {
		case s.Status == 0:
			note("no answer: "+s.Problem, s)
		case s.Status != http.StatusOK:
			note(fmt.Sprintf("HTTP %d", s.Status), s)
		case s.Version == "":
			note("HTTP 200 without a version: "+s.Problem, s)
		case s.Version != from && s.Version != to:
			note("version "+s.Version+", which is neither "+from+" nor "+to, s)
		case s.Version == from && from != to && s.At.After(switchedAt):
			note(fmt.Sprintf("version %s after the switch at %s", from, switchedAt.UTC().Format(time.RFC3339Nano)), s)
		default:
			bad = false
		}
		if bad {
			failed++
		} else if s.Version == to && s.At.After(switchedAt) {
			servedTo = true
		}
	}
	var problems []string
	if failed > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d requests failed", failed, len(samples)))
	}
	for _, kind := range order {
		f := findings[kind]
		problems = append(problems, fmt.Sprintf("%d x %s, first at %s", f.count, kind, f.first.At.UTC().Format(time.RFC3339Nano)))
	}
	if first := samples[0]; first.Version != from {
		problems = append(problems, fmt.Sprintf("the first request, at %s, was not answered by %s: the watch did not cover the change", first.At.UTC().Format(time.RFC3339Nano), from))
	}
	if !servedTo {
		problems = append(problems, fmt.Sprintf("no request sent after %s was answered by %s", switchedAt.UTC().Format(time.RFC3339Nano), to))
	}
	if len(problems) > 0 {
		return errors.New("the route did not serve the change without a failed request: " + strings.Join(problems, "; "))
	}
	return nil
}

// CellRelease is what the cell says about an environment's EnvironmentRelease.
type CellRelease struct {
	Revision         int64
	ObservedRevision int64
	Phase            string
	Ready            bool
}

// Settled reports whether the operator observed the release's revision and reports it Ready.
func (r CellRelease) Settled() bool { return r.Ready && r.ObservedRevision == r.Revision }

// ParseCellRelease reads the JSON of one EnvironmentRelease.
func ParseCellRelease(raw string) (CellRelease, error) {
	var release struct {
		Kind string `json:"kind"`
		Spec struct {
			Revision int64 `json:"revision"`
		} `json:"spec"`
		Status struct {
			ObservedRevision int64  `json:"observedRevision"`
			Phase            string `json:"phase"`
			Conditions       []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &release); err != nil {
		return CellRelease{}, fmt.Errorf("the EnvironmentRelease is not JSON: %w", err)
	}
	if release.Kind != "EnvironmentRelease" || release.Spec.Revision < 1 {
		return CellRelease{}, fmt.Errorf("not an EnvironmentRelease with a revision: %s", truncate(raw, 200))
	}
	got := CellRelease{Revision: release.Spec.Revision, ObservedRevision: release.Status.ObservedRevision, Phase: release.Status.Phase}
	for _, c := range release.Status.Conditions {
		if c.Type == "Ready" {
			got.Ready = c.Status == "True"
		}
	}
	return got, nil
}

// ReadCellRelease reads the EnvironmentRelease of the environment whose app namespace is
// namespace, on cell.
func ReadCellRelease(ctx context.Context, kubectl Kubectl, cell, namespace string) (CellRelease, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "environmentreleases.runtime.getloopscale.com", cellReleaseName, "-o", "json")
	if err != nil {
		return CellRelease{}, err
	}
	return ParseCellRelease(out)
}

// CountReadyPods counts the pods of a pod list that are Ready and not being deleted.
func CountReadyPods(raw string) (int, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return 0, fmt.Errorf("the pod list is not JSON: %w", err)
	}
	ready := 0
	for _, p := range list.Items {
		if p.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				ready++
			}
		}
	}
	return ready, nil
}

// ReadyAppPods counts the Ready pods of app in namespace on cell, whichever workload
// instance runs them.
func ReadyAppPods(ctx context.Context, kubectl Kubectl, cell, namespace, app string) (int, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "pods", "-l", appNameLabel+"="+app, "-o", "json")
	if err != nil {
		return 0, err
	}
	return CountReadyPods(out)
}

// DeployOutcome is what GET /api/v1/builds/{id} says about the deploy of a build.
type DeployOutcome struct {
	Status string `json:"deploy_status"`
	Error  string `json:"deploy_error"`
	Code   string `json:"deploy_error_code"`
}

// failureCode is the shape of the API's typed failure codes (api/internal/events
// FailureReason): upper case words joined by underscores, such as HEALTH_PROBE_FAILED.
var failureCode = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)*$`)

// ParseDeployOutcome reads the deploy fields of a build's answer.
func ParseDeployOutcome(raw string) (DeployOutcome, error) {
	var o DeployOutcome
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return o, fmt.Errorf("the build's answer is not JSON: %w: %s", err, truncate(raw, 200))
	}
	return o, nil
}

// FailedWithCode reports why the outcome is not a failed deploy that names its cause with a
// typed code, or nil when it is one.
func (o DeployOutcome) FailedWithCode() error {
	switch {
	case o.Status != "failed":
		return fmt.Errorf("deploy_status is %q, not failed", o.Status)
	case o.Code == "":
		return fmt.Errorf("the failed deploy has no deploy_error_code (deploy_error %q)", o.Error)
	case !failureCode.MatchString(o.Code):
		return fmt.Errorf("deploy_error_code %q is not a typed code", o.Code)
	}
	return nil
}
