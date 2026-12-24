// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
)

// DeployDescriptorPath is the file, at the repository root, that makes a
// GitHub repository deployable by push. It is the GitHub path's descriptor
// only: a CLI upload carries `.loopzero/services.json` instead, validated at the
// upload seam (docs/loopzerokit-loopzerocloud-seam.md). A repository never carries
// that file — it is build output — so the two paths read different files and
// neither accepts the other's.
const DeployDescriptorPath = "loopscale.yaml"

// DeployDescriptorPaths lists the names the descriptor is looked up under, in
// order. The second is the one earlier releases of the API wrote, read under the
// same schema. When a repository has both, the first in this list wins.
var DeployDescriptorPaths = []string{DeployDescriptorPath, "loopzero.yaml"}

// InvalidDeployDescriptorError says why a descriptor cannot be deployed. The
// message is written for the person who owns the repository.
type InvalidDeployDescriptorError struct {
	// Path is the file that was read. Empty means DeployDescriptorPath.
	Path   string
	Reason string
	// Problems names each field the schema or its rules refused, sorted by
	// field; empty when the file could not be read as YAML or is not a file.
	Problems []descriptor.Problem
}

func (e *InvalidDeployDescriptorError) Error() string {
	return e.file() + " " + e.Reason
}

// file is the descriptor the error is about.
func (e *InvalidDeployDescriptorError) file() string {
	if e.Path == "" {
		return DeployDescriptorPath
	}
	return e.Path
}

// ParseDeployDescriptorFile applies ParseDeployDescriptor to the content of
// path, so that a refusal names the file the repository has.
func ParseDeployDescriptorFile(path string, content []byte) (*descriptor.Descriptor, error) {
	parsed, err := ParseDeployDescriptor(content)
	var invalid *InvalidDeployDescriptorError
	if errors.As(err, &invalid) {
		invalid.Path = path
	}
	return parsed, err
}

// ParseDeployDescriptor is the one rule that decides whether a repository can
// be deployed from GitHub. Connect refuses what it refuses, and a push or a pull
// request deploys only what it accepts, so a repository can never be linked and
// then build nothing on every push.
//
// It is descriptor.Parse, the schema loop-cli validates the same file with
// (#1375): a field the schema does not declare, a value of the wrong type or out
// of its bounds, and a broken rule between fields are each refused by name.
func ParseDeployDescriptor(content []byte) (*descriptor.Descriptor, error) {
	parsed, err := descriptor.Parse(content)
	if err == nil {
		return parsed, nil
	}
	var invalid *descriptor.Error
	if !errors.As(err, &invalid) {
		return nil, fmt.Errorf("parse the deploy descriptor: %w", err)
	}
	return nil, &InvalidDeployDescriptorError{Reason: invalid.Error(), Problems: invalid.Problems}
}
