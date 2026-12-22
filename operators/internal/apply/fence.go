// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
)

// JournalFence is the create-uid webhook's fence on the operator's journals: it admits a
// CREATE on the journal of the namespace the object is created in.
type JournalFence struct {
	// Client reads and writes the journals. It must not be a cached client: the admission
	// decides on the resourceVersion it reads.
	Client client.Client
	// Namespace holds the journals.
	Namespace string
	// JournalName names the journal of an environment namespace.
	JournalName func(namespace string) string
}

// Admit runs the conditional update from open to admitted (ConfigMapJournal.Admit).
func (f JournalFence) Admit(ctx context.Context, req createuid.Request) error {
	j := &ConfigMapJournal{Client: f.Client, Reader: f.Client, Namespace: f.Namespace, Name: f.JournalName(req.Namespace)}
	return j.Admit(ctx, req)
}
