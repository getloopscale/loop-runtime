// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// LiveOwners is the barrier's admission check of the roots (barrier.Store.Admissible): a
// write that names a root among its owners, the Secret cert-manager writes for a Certificate
// root among them, is admitted only while that root is Preparing or Retained. Once a root is
// Retiring, nothing new hangs from it, so its deletion cannot leave a dependent behind.
func LiveOwners(b barrier.Record, a barrier.Attempt) error {
	if len(a.Owners) == 0 {
		return nil
	}
	// An environment whose roots were never opened has no root that could be retiring.
	if _, ok := b.Extra[keyRoots]; !ok {
		return nil
	}
	r, err := get(b)
	if err != nil {
		return err
	}
	for _, root := range r.Roots {
		if root.State == StatePreparing || root.State == StateRetained {
			continue
		}
		for _, ref := range a.Owners {
			if owns(r.Namespace, root, a.Namespace, ref) {
				return fmt.Errorf("%w: %s %s/%s names %s, which is %s", ErrOwnerNotLive, a.Verb, a.Namespace, a.Name, root.Name, root.State)
			}
		}
	}
	return nil
}

// owns reports whether the owner reference of a dependent in namespace names root, which
// lives in rootNamespace. An owner reference names an object of the dependent's namespace.
// Once the root's UID is on record, only that UID names it: an object of the same name with
// another UID is another object. Before that, its group and name do, and a reference whose
// API version does not parse is taken to name it.
func owns(rootNamespace string, root Root, namespace string, ref barrier.OwnerRef) bool {
	if namespace != rootNamespace {
		return false
	}
	if root.UID != "" {
		return ref.UID == root.UID
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err != nil || gv.Group == root.Group && ref.Name == root.Name
}

// dependentPending returns a pending write that names root, of the roots' namespace, among
// its owners, if any.
func dependentPending(b barrier.Record, namespace string, root Root) (barrier.Attempt, bool) {
	for _, id := range b.PendingIDs() {
		a := b.Pending[id]
		for _, ref := range a.Owners {
			if owns(namespace, root, a.Namespace, ref) {
				return a, true
			}
		}
	}
	return barrier.Attempt{}, false
}
