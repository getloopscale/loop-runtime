// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// The keys the cell operator's retirement writes in the environment's barrier record, with the
// barrier's own, before its first DELETE (A3 of the tombstone contract): the deletion's key,
// from the registration's tombstone, and the registration's restore generation.
const (
	RetireEpochKey             = "retire-epoch"
	RetireRevisionKey          = "retire-revision"
	RetireRestoreGenerationKey = "retire-restore-generation"
)

// DeliveryNamespaceLabel marks a namespace the registry writer created for an environment's
// deliveries. With the environment's label (barrier.EnvironmentLabel) it finds every namespace
// of an environment in the cell: the environment's UID is unique across tenants, and only the
// registry writer creates a namespace with both.
const DeliveryNamespaceLabel = "runtime.getloopscale.com/delivery-namespace"

// RecordRetirer is the agent's Retirer. The cell operator runs the retirement; the agent reads
// what it left and writes nothing: the environment's barrier record, and the namespaces still
// labeled for the environment.
type RecordRetirer struct {
	// Reader reads from the API server, never from a cache.
	Reader client.Reader
	// Namespace is the platform namespace, which holds the records.
	Namespace string
}

var _ Retirer = (*RecordRetirer)(nil)

// retireKey is the key a record's retirement holds, and false when the record holds none.
func retireKey(extra map[string]string) (Key, bool, error) {
	epoch, okEpoch := extra[RetireEpochKey]
	revision, okRevision := extra[RetireRevisionKey]
	if !okEpoch && !okRevision {
		return Key{}, false, nil
	}
	e, err := strconv.ParseInt(epoch, 10, 64)
	if err != nil {
		return Key{}, false, fmt.Errorf("the record's %s %q: %w", RetireEpochKey, epoch, err)
	}
	r, err := strconv.ParseInt(revision, 10, 64)
	if err != nil {
		return Key{}, false, fmt.Errorf("the record's %s %q: %w", RetireRevisionKey, revision, err)
	}
	return Key{Epoch: e, Revision: r}, true, nil
}

// Retiring returns the key of the retirement the operator recorded for the environment.
func (r *RecordRetirer) Retiring(ctx context.Context, environmentUID string) (Key, bool, error) {
	rec, err := barrier.ReadRecord(ctx, r.Reader, r.Namespace, environmentUID)
	if apierrors.IsNotFound(err) {
		return Key{}, false, nil
	}
	if err != nil {
		return Key{}, false, err
	}
	return retireKey(rec.Extra)
}

// Retire says whether the operator ended the retirement at a key not older than req's: the
// record is Deleted at that key, and no namespace of the environment is left in the cell.
func (r *RecordRetirer) Retire(ctx context.Context, req Retirement) (bool, string, error) {
	env := req.Identity.EnvironmentUID
	rec, err := barrier.ReadRecord(ctx, r.Reader, r.Namespace, env)
	if apierrors.IsNotFound(err) {
		return false, "the cell operator has not started the retirement", nil
	}
	if err != nil {
		return false, "", err
	}
	if rec.Phase != barrier.PhaseDeleted {
		return false, fmt.Sprintf("the record of %s is %s", env, rec.Phase), nil
	}
	k, ok, err := retireKey(rec.Extra)
	if err != nil {
		return false, "", err
	}
	if !ok || req.Key.internal().newerThan(k.internal()) {
		return false, fmt.Sprintf("the record of %s is Deleted at %s, older than the retirement's %s", env, k.internal(), req.Key.internal()), nil
	}
	var left corev1.NamespaceList
	if err := r.Reader.List(ctx, &left, client.MatchingLabels{DeliveryNamespaceLabel: "true", barrier.EnvironmentLabel: env}); err != nil {
		return false, "", fmt.Errorf("list the namespaces of %s: %w", env, err)
	}
	if len(left.Items) > 0 {
		names := make([]string, 0, len(left.Items))
		for _, n := range left.Items {
			names = append(names, n.Name)
		}
		return false, fmt.Sprintf("namespaces of %s are left in the cell: %s", env, strings.Join(names, ", ")), nil
	}
	return true, "", nil
}
