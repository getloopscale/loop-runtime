// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// BuildContextEnv names the kubectl context of the cluster that runs the builds.
const BuildContextEnv = "LOOP_RUNTIME_DOGFOOD_BUILD_CONTEXT"

// BuildSource is the source archive a build's clone step downloaded: the digest of the
// archive and the id of the stored object. The object id is the id of the publish that
// wrote the object, so a second store of the same archive gets a new one.
type BuildSource struct {
	Digest string
	Object string
}

// BuildSourceOf reads, from the build's Workflow on the build cluster, the archive its
// clone step was given. Every attempt of the step must name the same one.
func BuildSourceOf(ctx context.Context, kubectl Kubectl, buildContext, buildID string) (BuildSource, error) {
	if buildContext == "" {
		return BuildSource{}, fmt.Errorf("no build cluster to read build %s from: set %s to its kubectl context", buildID, BuildContextEnv)
	}
	out, err := kubectl(ctx, "--context", buildContext, "-n", "argo", "get", "workflows",
		"-l", "runtime.getloopscale.com/build-id="+buildID, "-o", "json")
	if err != nil {
		return BuildSource{}, err
	}
	var list struct {
		Items []struct {
			Status struct {
				Nodes map[string]struct {
					DisplayName string `json:"displayName"`
					Inputs      struct {
						Parameters []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"parameters"`
					} `json:"inputs"`
				} `json:"nodes"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return BuildSource{}, fmt.Errorf("read the Workflow of build %s: %w", buildID, err)
	}
	if len(list.Items) != 1 {
		return BuildSource{}, fmt.Errorf("build %s has %d Workflows on %s, want 1", buildID, len(list.Items), buildContext)
	}
	var found *BuildSource
	for _, node := range list.Items[0].Status.Nodes {
		if !strings.HasPrefix(node.DisplayName, "clone-repo") {
			continue
		}
		var source BuildSource
		for _, p := range node.Inputs.Parameters {
			switch p.Name {
			case "source-digest":
				source.Digest = p.Value
			case "source-object":
				source.Object = p.Value
			}
		}
		if source.Digest == "" || source.Object == "" {
			return BuildSource{}, fmt.Errorf("the clone step %s of build %s names no source archive: %+v", node.DisplayName, buildID, source)
		}
		if found != nil && *found != source {
			return BuildSource{}, fmt.Errorf("the clone steps of build %s name two archives: %+v and %+v", buildID, *found, source)
		}
		found = &source
	}
	if found == nil {
		return BuildSource{}, fmt.Errorf("the Workflow of build %s has no clone step", buildID)
	}
	return *found, nil
}
