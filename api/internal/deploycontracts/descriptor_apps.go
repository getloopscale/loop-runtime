// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"sort"

	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
)

// ConvertDescriptorApps maps the apps of a deploy descriptor into the []AppSpec
// BuildOrchestrator submits, sorted by name.
//
// It is the one conversion for both GitHub paths, the push deploy and the pull
// request preview: when it lived in each of them, the preview lost `start` and
// failed while the push deployed the same file. The descriptor has passed its
// schema (descriptor.Parse), so every field is typed and its defaults applied;
// nothing here reads a raw map (#1375).
func ConvertDescriptorApps(apps map[string]descriptor.App) []AppSpec {
	names := make([]string, 0, len(apps))
	for name := range apps {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]AppSpec, 0, len(apps))
	for _, name := range names {
		app := apps[name]
		spec := AppSpec{
			Name:       name,
			Type:       app.Type,
			Runtime:    app.Runtime,
			Path:       app.Path,
			Port:       app.Port,
			Start:      app.Start,
			HealthPath: app.Healthcheck,
			// Replicas 0 leaves the count to the renderer (two, for availability),
			// as a push did before the descriptor had a schema.
			Replicas:       app.Replicas,
			TimeoutSeconds: app.Timeout,
			// Secrets is not carried: the renderer would then wait for an
			// app-scoped Secret, and a secret set for the whole environment does
			// not satisfy it. A push never carried it; loopscale deploy reads it to
			// check the secrets before the upload.
		}
		if app.Autoscaling != nil {
			spec.Autoscaling = &AppAutoscalingSpec{
				MinReplicas: app.Autoscaling.Min,
				MaxReplicas: app.Autoscaling.Max,
				TargetCPU:   app.Autoscaling.TargetCPU,
			}
		}
		out = append(out, spec)
	}
	return out
}
