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
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
)

// syncTimeoutHeadline opens every sync timeout reason. Consumers match it, so
// the details follow it instead of replacing it.
const syncTimeoutHeadline = "Sync timeout: service did not become healthy within the time limit"

// diagnosticsTimeout bounds the read of the pods' events on a sync timeout.
const diagnosticsTimeout = 15 * time.Second

// probedApp is a server app of a release and the probe its pods answer.
type probedApp struct {
	name     string
	workload string
	path     string
	port     int
}

// probedApps lists the release's server apps with the path and port their
// probes request, the way the renderer writes them.
func probedApps(release *db.Release) ([]probedApp, error) {
	if release.Apps == nil {
		return nil, nil
	}
	var specs []db.BuildAppSpec
	if err := json.Unmarshal(release.Apps, &specs); err != nil {
		return nil, fmt.Errorf("release %s: parse app specs: %w", release.ID, err)
	}
	var apps []probedApp
	for _, spec := range specs {
		if spec.Rendering == "static" {
			continue
		}
		app := probedApp{
			name:     spec.Name,
			workload: fmt.Sprintf("%s-%s", release.ProjectID, spec.Name),
			path:     spec.HealthPath,
			port:     spec.Port,
		}
		if app.path == "" {
			app.path = manifests.DefaultHealthPath
		}
		if app.port == 0 {
			app.port = manifests.DefaultAppPort
		}
		apps = append(apps, app)
	}
	return apps, nil
}

// syncTimeoutReason says why a release did not become healthy: for each server
// app, the last probe failure its pods reported, or the probe it declares when
// no failure could be read (#428).
func (r *ReleaseConvergenceLoop) syncTimeoutReason(ctx context.Context, release *db.Release, argoAppName string) string {
	apps, err := probedApps(release)
	if err != nil {
		r.logger.Error("release convergence: sync timeout without probe details", "release_id", release.ID, "error", err)
		return syncTimeoutHeadline
	}
	if len(apps) == 0 {
		return syncTimeoutHeadline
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
		}
	}
	details := make([]string, 0, len(apps))
	for _, app := range apps {
		if f, ok := failures[app.workload]; ok {
			details = append(details, app.name+": "+describeProbeFailure(app, f))
			continue
		}
		details = append(details, fmt.Sprintf("%s is probed with GET :%d%s", app.name, app.port, app.path))
	}
	return syncTimeoutHeadline + ". " + strings.Join(details, ". ") + "."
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
	if f.Reason == "BackOff" {
		return fmt.Sprintf("container %s keeps restarting %s; read its output with loopscale logs", f.Container, counted)
	}
	kind := "a"
	if m := probeKindPattern.FindStringSubmatch(f.Message); m != nil {
		kind = strings.ToLower(m[1])
	}
	request := fmt.Sprintf("%s probe GET :%d%s", kind, app.port, app.path)
	switch {
	case probeCodePattern.MatchString(f.Message):
		code := probeCodePattern.FindStringSubmatch(f.Message)[1]
		return fmt.Sprintf("%s answered %s %s; set services.json healthcheck to a path your server answers with 200",
			request, code, counted)
	case strings.Contains(f.Message, probeRefusedText):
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
