// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package registrytoken mints, for every tenant namespace of a cell, a registry token that
// reads only that tenant's repositories, and keeps it as the docker config Secret the
// sigstore policy-controller reads image signatures with (#56).
//
// The policy-controller builds the keychain of a ClusterImagePolicy's
// signaturePullSecrets in the namespace of the pod being admitted, not in its own. One
// shared token next to the controller is therefore never found, and a shared token in
// every namespace would let one tenant's namespace hold a credential for every other
// tenant's images. Each namespace gets a token minted under a session policy that
// intersects the cell's registry role with the tenant's repository prefix.
package registrytoken

import "github.com/getloopscale/loop-runtime/operators/internal/constants"

const (
	// ManagerName marks the Secrets this package writes. A Secret of the same name without
	// it belongs to someone else and is never overwritten or deleted.
	ManagerName = "loop-runtime-registry-token-minter"

	// LabelManagedBy carries ManagerName on every Secret the minter writes.
	LabelManagedBy = constants.LabelManagedBy

	// LabelTenant names the tenant a namespace belongs to, and the tenant a token was
	// minted for.
	LabelTenant = constants.LabelTenant

	// LabelImageSignatureInclude is the namespace opt-in into the policy-controller; only
	// namespaces that carry it with "true" get a token.
	LabelImageSignatureInclude = constants.LabelImageSignatureInclude

	// AnnotationRefreshAt is when the minter renews the token (RFC 3339, UTC).
	AnnotationRefreshAt = "runtime.getloopscale.com/registry-token-refresh-at"

	// AnnotationExpiresAt is when the registry stops accepting the token (RFC 3339, UTC).
	AnnotationExpiresAt = "runtime.getloopscale.com/registry-token-expires-at"
)
