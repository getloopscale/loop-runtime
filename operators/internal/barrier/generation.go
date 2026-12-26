// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaderGenerationName is the ConfigMap, in the platform namespace, that holds the cell
// operator's leader generation. The admission policy loop-runtime-leader-generation (chart
// loop-runtime-admission-policies) lets only the operator write it, only from 1 and one step
// at a time, and lets no one delete it.
const LeaderGenerationName = "loop-runtime-leader-generation"

const keyLeaderGeneration = "generation"

// ErrGenerationTaken: another acquisition raised the leader generation from the same read.
// The leader that gets it has no generation of its own and writes nothing.
var ErrGenerationTaken = errors.New("another acquisition raised the leader generation from the same read")

// Generations is the cell operator's leader generation: a fencing token of its own, raised by
// one at each acquisition of leadership, before the leader's first write. The Lease's
// leaseTransitions is not one: it starts again at 0 when the Lease is created again, and a
// leader below the generation a record holds would be refused by Advance for good.
type Generations struct {
	// Client reads from the API server, never from a cache: the raise is conditional on the
	// resourceVersion it read.
	Client    client.Client
	Namespace string
}

// Next raises the leader generation by one and returns it. The raise is a create, or an update
// conditional on the resourceVersion read, so of two acquisitions on the same read one gets
// ErrGenerationTaken. An answer lost after the raise loses that generation: the next call raises
// it again, and the generations stay increasing, with a gap.
func (g Generations) Next(ctx context.Context) (int64, error) {
	cm := &corev1.ConfigMap{}
	err := g.Client.Get(ctx, client.ObjectKey{Namespace: g.Namespace, Name: LeaderGenerationName}, cm)
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: g.Namespace, Name: LeaderGenerationName},
			Data:       map[string]string{keyLeaderGeneration: "1"},
		}
		if err := g.Client.Create(ctx, cm); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return 0, fmt.Errorf("barrier: %w: %v", ErrGenerationTaken, err)
			}
			return 0, fmt.Errorf("barrier: create the leader generation: %w", err)
		}
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("barrier: read the leader generation: %w", err)
	}
	current, err := strconv.ParseInt(cm.Data[keyLeaderGeneration], 10, 64)
	if err != nil || current < 1 {
		return 0, fmt.Errorf("barrier: the leader generation %s/%s holds %q, not a generation", g.Namespace, LeaderGenerationName, cm.Data[keyLeaderGeneration])
	}
	cm.Data = map[string]string{keyLeaderGeneration: strconv.FormatInt(current+1, 10)}
	if err := g.Client.Update(ctx, cm); err != nil {
		if apierrors.IsConflict(err) {
			return 0, fmt.Errorf("barrier: %w: %v", ErrGenerationTaken, err)
		}
		return 0, fmt.Errorf("barrier: raise the leader generation to %d: %w", current+1, err)
	}
	return current + 1, nil
}
