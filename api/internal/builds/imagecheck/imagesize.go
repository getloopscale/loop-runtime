// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import "context"

// imageIndex is the part of an image index the registry double reads.
type imageIndex struct {
	Manifests []struct {
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations"`
	} `json:"manifests"`
}

// ImageSize is the compressed size, in bytes, of the image at digest in repository.
func (e ECR) ImageSize(ctx context.Context, repository, digest string) (int64, error) {
	return 0, nil
}
