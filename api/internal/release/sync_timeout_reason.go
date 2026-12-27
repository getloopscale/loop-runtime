// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// syncTimeoutHeadline opens every sync timeout reason. Consumers match it, so
// the details follow it instead of replacing it.
const syncTimeoutHeadline = "Sync timeout: service did not become healthy within the time limit"

// diagnosticsTimeout bounds the read of the pods' events on a sync timeout.
const diagnosticsTimeout = 15 * time.Second

// BuildAppsReader reads the app specs a build was submitted with, which hold
// the port and the healthcheck path the release's probes request.
type BuildAppsReader interface {
	GetBuildApps(ctx context.Context, buildID string) ([]db.BuildAppSpec, error)
}

// WithBuildApps wires the read of a build's app specs, so a sync timeout names
// the path and port the probes request (#428).
func (r *ReleaseConvergenceLoop) WithBuildApps(b BuildAppsReader) *ReleaseConvergenceLoop {
	r.buildApps = b
	return r
}

// probedApp is a server app of a release and the probe its pods answer. An
// empty path means the build's specs could not be read, so the request the
// probes make is unknown.
type probedApp struct {
	name     string
	workload string
	path     string
	port     int
}

// request is the probe's request, "GET :3000/ready", or "" when unknown.
func (a probedApp) request() string {
	if a.path == "" {
		return ""
	}
	return fmt.Sprintf("GET :%d%s", a.port, a.path)
}

// probedApps lists the release's server apps with the path and port their
// probes request, the way the renderer writes them. Those come from the
// build's app specs: the release's own apps carry names and images only. When
// the specs cannot be read the apps come from the release, without a request.
func (r *ReleaseConvergenceLoop) probedApps(ctx context.Context, release *db.Release) ([]probedApp, error) {
	if r.buildApps != nil {
		specs, err := r.buildApps.GetBuildApps(ctx, release.BuildID)
		if err == nil && len(specs) > 0 {
			return serverApps(release.ProjectID, specs, true), nil
		}
		if err != nil {
			r.logger.Warn("release convergence: could not read the build's app specs, the sync timeout names no probe path",
				"release_id", release.ID, "build_id", release.BuildID, "error", err)
		}
	}
	if release.Apps == nil {
		return nil, nil
	}
	var specs []db.BuildAppSpec
	if err := json.Unmarshal(release.Apps, &specs); err != nil {
		return nil, fmt.Errorf("release %s: parse apps: %w", release.ID, err)
	}
	return serverApps(release.ProjectID, specs, false), nil
}

// serverApps keeps the apps that run pods. With known set, the specs are the
// build's and their port and path, or the renderer's defaults, are the probe's.
func serverApps(project string, specs []db.BuildAppSpec, known bool) []probedApp {
	var apps []probedApp
	for _, spec := range specs {
		if spec.Rendering == "static" || spec.IsRun() {
			continue
		}
		app := probedApp{name: spec.Name, workload: fmt.Sprintf("%s-%s", project, spec.Name)}
		if known {
			app.path, app.port = spec.HealthPath, spec.Port
			if app.path == "" {
				app.path = manifests.DefaultHealthPath
			}
			if app.port == 0 {
				app.port = manifests.DefaultAppPort
			}
		}
		apps = append(apps, app)
	}
	return apps
}

// syncTimeoutReason says why a release did not become healthy: for each server
// app, the last probe failure its pods reported, or the probe it declares when
// no failure could be read (#428). outcome is the metrics.DeploysTotal status it
// supports: app_unhealthy when a pod's events blame the app, failed otherwise. code is
// the event's reason_code: a probe the app failed outranks an image that could not be
// pulled, and SYNC_TIMEOUT means no pod reported either.
func (r *ReleaseConvergenceLoop) syncTimeoutReason(ctx context.Context, release *db.Release, argoAppName string) (reason, outcome string, code events.FailureReason) {
	outcome, code = metrics.DeployFailed, events.FailureSyncTimeout
	apps, err := r.probedApps(ctx, release)
	if err != nil {
		r.logger.Error("release convergence: sync timeout without probe details", "release_id", release.ID, "error", err)
		return syncTimeoutHeadline, outcome, code
	}
	if len(apps) == 0 {
		return syncTimeoutHeadline, outcome, code
	}
	failures := map[string]deploycontracts.ProbeFailure{}
	if r.diagnostics != nil {
		workloads := make([]string, 0, len(apps))
		for _, app := range apps {
			workloads = append(workloads, app.workload)
		}
		readCtx, cancel := context.WithTimeout(ctx, diagnosticsTimeout)
		found, readErr := r.diagnostics.ProbeFailures(readCtx, argoAppName, workloads)
		cancel()
		if readErr != nil {
			r.logger.Warn("release convergence: could not read the probe failures of the release's pods",
				"release_id", release.ID, "app", argoAppName, "error", readErr)
		}
		for _, f := range found {
			failures[f.Workload] = f
			switch {
			case appIsAtFault(f):
				outcome, code = metrics.DeployAppUnhealthy, events.FailureHealthProbe
			case code != events.FailureHealthProbe:
				code = events.FailureImagePull
			}
		}
	}
	details := make([]string, 0, len(apps))
	for _, app := range apps {
		if f, ok := failures[app.workload]; ok {
			details = append(details, app.name+": "+describeProbeFailure(app, f))
			continue
		}
		if app.request() == "" {
			details = append(details, app.name+": no probe result could be read")
			continue
		}
		details = append(details, fmt.Sprintf("%s is probed with %s", app.name, app.request()))
	}
	return syncTimeoutHeadline + ". " + strings.Join(details, ". ") + ".", outcome, code
}

// appIsAtFault reports whether a pod's failure is the app's own: it answered its probe
// wrong or crashed. An image that cannot be pulled backs off too, and that is the
// platform's failure, since the platform built and pushed the image.
func appIsAtFault(f deploycontracts.ProbeFailure) bool {
	return f.Reason != "BackOff" || !strings.Contains(f.Message, "pulling image")
}

var (
	probeKindPattern  = regexp.MustCompile(`^(\w+) probe failed: `)
	probeCodePattern  = regexp.MustCompile(`statuscode: (\d{3})`)
	probeRefusedText  = "connection refused"
	probeTimeoutTexts = []string{"Client.Timeout exceeded", "context deadline exceeded", "i/o timeout"}
)

// describeProbeFailure turns a kubelet event into what the user can act on: the
// probe, the request it made, what it got and what to change.
func describeProbeFailure(app probedApp, f deploycontracts.ProbeFailure) string {
	counted := fmt.Sprintf("(container %s, %d failures)", f.Container, f.Count)
	if f.Reason == "BackOff" && !appIsAtFault(f) {
		return fmt.Sprintf("the image of container %s could not be pulled %s; retry the deploy, and contact support if it fails again", f.Container, counted)
	}
	if f.Reason == "BackOff" {
		return fmt.Sprintf("container %s keeps restarting %s; read its output with loopscale logs", f.Container, counted)
	}
	kind := "a"
	if m := probeKindPattern.FindStringSubmatch(f.Message); m != nil {
		kind = strings.ToLower(m[1])
	}
	request := kind + " probe"
	if app.request() != "" {
		request += " " + app.request()
	}
	switch {
	case probeCodePattern.MatchString(f.Message):
		code := probeCodePattern.FindStringSubmatch(f.Message)[1]
		return fmt.Sprintf("%s answered %s %s; set services.json healthcheck to a path your server answers with 200",
			request, code, counted)
	case strings.Contains(f.Message, probeRefusedText):
		if app.port == 0 {
			return fmt.Sprintf("%s refused the connection %s; make the server listen on the port the %s variable names",
				request, counted, manifests.PortEnvName)
		}
		return fmt.Sprintf("%s refused the connection %s; make the server listen on port %d (the %s variable)",
			request, counted, app.port, manifests.PortEnvName)
	case containsAny(f.Message, probeTimeoutTexts):
		return fmt.Sprintf("%s got no answer within the probe timeout %s; make that path answer faster",
			request, counted)
	}
	return fmt.Sprintf("%s failed %s: %s", request, counted, f.Message)
}

func containsAny(s string, parts []string) bool {
	for _, p := range parts {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}
