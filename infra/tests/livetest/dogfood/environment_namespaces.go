// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// EnvironmentNamespace is a tenant namespace as a cell holds it: the cell, the
// (project, environment) its labels name, and whether its deletion has begun.
type EnvironmentNamespace struct {
	Cell        string
	Project     string
	Environment string
	Terminating bool
}

// FindEnvironmentNamespace looks for namespace on each of contexts and returns where it is
// and the project and environment its labels name. found is false when no cell holds it. A
// cell that cannot be read is an error, never a cell without the namespace, and a namespace
// held by two cells is an error too.
func FindEnvironmentNamespace(ctx context.Context, kubectl Kubectl, contexts []string, namespace string) (EnvironmentNamespace, bool, error) {
	jsonpath := fmt.Sprintf(`jsonpath={.metadata.labels.%s}{"/"}{.metadata.labels.%s}{"/"}{.metadata.deletionTimestamp}`,
		escapeLabelKey(naming.LabelProject), escapeLabelKey(naming.LabelEnvironment))
	var held []EnvironmentNamespace
	for _, cell := range contexts {
		out, err := kubectl(ctx, "--context", cell, "get", "namespace", namespace, "--ignore-not-found", "-o", jsonpath)
		if err != nil {
			return EnvironmentNamespace{}, false, fmt.Errorf("look for the namespace %s on %s: %w", namespace, cell, err)
		}
		out = strings.TrimSpace(out)
		if out == "" {
			continue
		}
		project, rest, _ := strings.Cut(out, "/")
		environment, deletion, _ := strings.Cut(rest, "/")
		held = append(held, EnvironmentNamespace{Cell: cell, Project: project, Environment: environment, Terminating: deletion != ""})
	}
	switch len(held) {
	case 0:
		return EnvironmentNamespace{}, false, nil
	case 1:
		return held[0], true, nil
	}
	return EnvironmentNamespace{}, false, fmt.Errorf("the namespace %s is on more than one cell: %+v", namespace, held)
}

// escapeLabelKey escapes the dots of a label key for a kubectl jsonpath.
func escapeLabelKey(key string) string {
	return strings.ReplaceAll(key, ".", `\.`)
}
