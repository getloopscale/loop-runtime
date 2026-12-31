// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// EnvironmentLabel marks a namespace of an environment; its value is the environment.
const EnvironmentLabel = "runtime.getloopscale.com/environment"

var (
	// ErrIncompleteListing: some namespaced resource could not be discovered or listed.
	ErrIncompleteListing = errors.New("the listing of the namespace is incomplete")
	// ErrNotAbsent: a namespace still holds objects, is not terminating, or is not on record.
	ErrNotAbsent = errors.New("the environment's namespaces are not empty")
)

// Absence is the proof that an environment's namespaces were found empty, taken on the
// record at one version, after the drain. Only Verifier.Verify makes one, and MarkDeleted
// takes nothing else: no other path moves an environment to Deleted.
type Absence struct {
	environment string
	version     string
	listing     AbsenceListing
}

// Verifier proves that the namespaces of an environment are empty.
type Verifier struct {
	Client    client.Client
	Discovery discovery.DiscoveryInterface
	Dynamic   dynamic.Interface
}

// Verify proves that a drained environment's namespaces are empty. The namespaces are the
// ones on the environment's record; a namespace labeled for the environment that the record
// does not name refuses the proof.
//
// A namespace's 404 proves nothing by itself: the API server stores a CREATE admitted before
// the deletion into a namespace already gone. Each namespace is held (Writer.Hold) until the
// operator releases it here, which it does only once the namespace terminates, the record is
// drained (from then on no write of the operator can land) and a listing through the hold
// finds nothing else. The release is put on record before the hold's finalizer is removed;
// a namespace counts as empty once its release is on record, and a namespace gone without
// one refuses the proof. A pass that releases a namespace returns the proof only if every
// namespace is released; the caller verifies again until it does.
//
// The proof holds for the record as it was read: any change to the record makes MarkDeleted
// refuse it.
func (v *Verifier) Verify(ctx context.Context, writes *Store, environment string) (Absence, error) {
	r, err := writes.Get(ctx, environment)
	if err != nil {
		return Absence{}, err
	}
	if !r.Drained() {
		return Absence{}, fmt.Errorf("%w: %s is %s with %d pending (%s)", ErrNotDrained, environment, r.Phase, len(r.Pending), strings.Join(r.PendingIDs(), ", "))
	}
	// The namespaces labeled for the environment, read live: through the dynamic client, which
	// has no cache, with no resourceVersion, so the API server answers from etcd. A record that
	// names no namespace (an environment the cell never provisioned) is proved by this list
	// alone, and a cached list could miss a namespace created a moment ago.
	labeled, err := v.Dynamic.Resource(corev1.SchemeGroupVersion.WithResource("namespaces")).List(ctx,
		metav1.ListOptions{LabelSelector: EnvironmentLabel + "=" + environment})
	if err != nil {
		return Absence{}, fmt.Errorf("list the namespaces of %s: %w", environment, err)
	}
	if labeled.GetContinue() != "" {
		return Absence{}, fmt.Errorf("%w: the listing of the namespaces of %s came in pages", ErrIncompleteListing, environment)
	}
	for _, ns := range labeled.Items {
		if !slices.Contains(r.Namespaces, ns.GetName()) {
			return Absence{}, fmt.Errorf("%w: namespace %s is labeled for %s but not on its record", ErrNotAbsent, ns.GetName(), environment)
		}
	}
	listing := AbsenceListing{ResourceVersion: labeled.GetResourceVersion(), Namespaces: len(labeled.Items)}
	// Every namespace is read against the record at this version: a write since (a cleanup
	// CREATE admitted and ended, a resolution) may have let something land after a read, and
	// the pass then proves nothing (#1236). Its own releases are written on condition of it.
	read := r.version
	var resources []schema.GroupVersionResource
	for _, name := range r.Namespaces {
		ns := &corev1.Namespace{}
		err := v.Client.Get(ctx, client.ObjectKey{Name: name}, ns)
		releasedUID, released := r.ReleasedUID(name)
		switch {
		case apierrors.IsNotFound(err) && released:
			// The namespace controller may have checked the namespace before the hold was
			// stored and finalized it after the release went on record: the hold is then left
			// under the gone name with its finalizer, and is collected like a late one.
			if err := v.Client.Get(ctx, client.ObjectKey{Namespace: name, Name: HoldName}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
				if err != nil {
					return Absence{}, fmt.Errorf("read the hold of the gone namespace %s: %w", name, err)
				}
				return Absence{}, v.collectGone(ctx, writes, environment, name)
			}
			continue
		case apierrors.IsNotFound(err):
			return Absence{}, v.collectGone(ctx, writes, environment, name)
		case err != nil:
			return Absence{}, fmt.Errorf("read namespace %s: %w", name, err)
		case ns.Labels[CleanupLabel] == environment && ns.Status.Phase != corev1.NamespaceTerminating:
			// Created again for cleanup and not deleted yet: the operator stopped in between.
			if err := v.Client.Delete(ctx, ns, client.Preconditions{UID: &ns.UID}); err != nil && !apierrors.IsNotFound(err) {
				return Absence{}, fmt.Errorf("delete namespace %s, created again for cleanup: %w", name, err)
			}
			return Absence{}, fmt.Errorf("%w: namespace %s, created again for cleanup, is being deleted", ErrNotAbsent, name)
		case released && releasedUID != ns.UID && ns.Labels[CleanupLabel] == environment:
			// Created again for cleanup after the release: the record was drained and the
			// listing found nothing then, and nothing is created in the namespace now, so its
			// hold is released at once and the namespace controller deletes what is left.
			if err := v.releaseLeft(ctx, name, ns.UID); err != nil {
				return Absence{}, err
			}
			return Absence{}, fmt.Errorf("%w: namespace %s, created again for cleanup after its release, is being deleted", ErrNotAbsent, name)
		case released && releasedUID != ns.UID:
			return Absence{}, fmt.Errorf("%w: namespace %s was created again (UID %s) after the release of UID %s", ErrNotAbsent, name, ns.UID, releasedUID)
		case ns.Status.Phase != corev1.NamespaceTerminating:
			return Absence{}, fmt.Errorf("%w: namespace %s is %s", ErrNotAbsent, name, ns.Status.Phase)
		}
		hold := &rbacv1.RoleBinding{}
		err = v.Client.Get(ctx, client.ObjectKey{Namespace: name, Name: HoldName}, hold)
		// What the hold read found, the hold or its absence, is the namespace's only if the
		// namespace kept its UID across the read: one finalized and created again in between
		// has a hold, or none yet, of its own.
		again := &corev1.Namespace{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: name}, again); err != nil {
			return Absence{}, fmt.Errorf("%w: read namespace %s again after its hold: %w", ErrNotAbsent, name, err)
		}
		if again.UID != ns.UID {
			return Absence{}, fmt.Errorf("%w: namespace %s was created again (UID %s) while its hold was read", ErrNotAbsent, name, again.UID)
		}
		switch {
		case apierrors.IsNotFound(err) && released:
			continue
		case apierrors.IsNotFound(err):
			return Absence{}, fmt.Errorf("%w: %w: namespace %s has no hold", ErrNotAbsent, ErrNotHeld, name)
		case err != nil:
			return Absence{}, fmt.Errorf("read the hold of %s: %w", name, err)
		}
		if !released {
			if err := held(hold); err != nil {
				return Absence{}, fmt.Errorf("%w: %w", ErrNotAbsent, err)
			}
			if resources == nil {
				if resources, err = v.resources(r.GVRs()); err != nil {
					return Absence{}, err
				}
			}
			if err := v.empty(ctx, resources, name); err != nil {
				return Absence{}, err
			}
			if read, err = writes.markReleasedAt(ctx, environment, name, ns.UID, read); err != nil {
				return Absence{}, err
			}
		}
		if err := v.release(ctx, hold); err != nil {
			return Absence{}, err
		}
		// The namespace controller deletes what a check of its listed. A hold it has not
		// deleted yet was stored after that check, and the namespace may be finalized on it,
		// the hold left under the gone name (#1202): the proof waits for the controller to
		// delete it, or for the namespace to go and the hold to be collected.
		if hold.DeletionTimestamp.IsZero() {
			return Absence{}, fmt.Errorf("%w: the namespace controller has not deleted the hold of %s yet", ErrNotAbsent, name)
		}
		// A deletion timestamp means the DELETE was accepted, not that the hold is gone: a
		// finalizer other than the operator's keeps it stored, and the namespace terminating
		// on it (#1242).
		if len(hold.Finalizers) > 0 {
			return Absence{}, fmt.Errorf("%w: the hold of %s is kept by the finalizers %v", ErrNotAbsent, name, hold.Finalizers)
		}
	}
	if r, err = writes.Get(ctx, environment); err != nil {
		return Absence{}, err
	}
	if r.version != read {
		return Absence{}, fmt.Errorf("%w: the record of %s changed during the proof, from version %s to %s", ErrNotAbsent, environment, read, r.version)
	}
	for _, name := range r.Namespaces {
		if _, ok := r.ReleasedUID(name); !ok || !r.Drained() {
			return Absence{}, fmt.Errorf("%w: the record of %s changed during the proof", ErrNotAbsent, environment)
		}
	}
	return Absence{environment: environment, version: r.version, listing: listing}, nil
}

// Finish proves the environment's namespaces empty and marks it deleted with that proof.
func (v *Verifier) Finish(ctx context.Context, writes *Store, environment string) error {
	proof, err := v.Verify(ctx, writes, environment)
	if err != nil {
		return err
	}
	return writes.MarkDeleted(ctx, proof)
}

// collectGone answers for a namespace of the environment that is gone without its release on
// record. Without a hold under its name, nothing shows it was empty. With one, the hold's own
// CREATE was stored after the namespace went (#1202), and so may have been anything else: the
// API server keeps all of it under the name, and refuses every update there, so the hold's
// finalizer cannot be removed. The operator puts the cleanup on record, creates the namespace
// again marked with CleanupLabel only, and deletes it: the namespace controller deletes what
// was left, while the hold keeps the namespace until the proof releases it as it does for any
// terminating namespace. It always returns an error: the proof goes on at the next pass.
func (v *Verifier) collectGone(ctx context.Context, writes *Store, environment, name string) error {
	hold := &rbacv1.RoleBinding{}
	err := v.Client.Get(ctx, client.ObjectKey{Namespace: name, Name: HoldName}, hold)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: namespace %s is gone and its hold was never released: nothing shows it was empty", ErrNotAbsent, name)
	case err != nil:
		return fmt.Errorf("read the hold of the gone namespace %s: %w", name, err)
	}
	if err := writes.MarkCleanup(ctx, environment, name); err != nil {
		return err
	}
	r, err := writes.Get(ctx, environment)
	if err != nil {
		return err
	}
	// Sent as an attempt: the cleanup admission puts it on record, and its answer ends it.
	w := &Writer{Client: v.Client, Record: writes, Environment: environment, Generation: r.Generation}
	again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{CleanupLabel: environment}}}
	if _, err := w.Create(ctx, again); err != nil {
		return fmt.Errorf("create namespace %s again for cleanup: %w", name, err)
	}
	if err := v.Client.Delete(ctx, again, client.Preconditions{UID: &again.UID}); err != nil {
		return fmt.Errorf("delete namespace %s, created again for cleanup: %w", name, err)
	}
	return fmt.Errorf("%w: namespace %s was gone with its hold left under its name: created again and deleted to collect it", ErrNotAbsent, name)
}

// releaseLeft releases the hold of a namespace created again for cleanup, if it is there, and
// only if the namespace kept the UID the pass read across the read of the hold: one finalized
// and created again in between has a hold of its own (#1238).
func (v *Verifier) releaseLeft(ctx context.Context, namespace string, uid types.UID) error {
	hold := &rbacv1.RoleBinding{}
	err := v.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: HoldName}, hold)
	again := &corev1.Namespace{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: namespace}, again); err != nil {
		return fmt.Errorf("%w: read namespace %s again after its hold: %w", ErrNotAbsent, namespace, err)
	}
	if again.UID != uid {
		return fmt.Errorf("%w: namespace %s was created again (UID %s) while its hold was read", ErrNotAbsent, namespace, again.UID)
	}
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("read the hold of %s, created again for cleanup: %w", namespace, err)
	}
	return v.release(ctx, hold)
}

// release removes HoldFinalizer from the hold, conditional on the version read.
func (v *Verifier) release(ctx context.Context, hold *rbacv1.RoleBinding) error {
	if !slices.Contains(hold.Finalizers, HoldFinalizer) {
		return nil
	}
	hold.Finalizers = slices.DeleteFunc(hold.Finalizers, func(f string) bool { return f == HoldFinalizer })
	if err := v.Client.Update(ctx, hold); err != nil {
		return fmt.Errorf("release the hold of %s: %w", hold.Namespace, err)
	}
	return nil
}

// empty returns nil only if a complete listing of a terminating namespace finds nothing but
// its hold and its CellEnvironment: every namespaced resource the API discovers, and every
// resource the operator wrote to, at the version it wrote through. The CellEnvironment is the
// delivery policies' parameter, which the registry writer writes and holds with
// CellEnvironmentFinalizer so that it outlives everything they judge (#2030); the retirement
// releases it after this proof.
//
// Premise: the writes the proof must see are the operator's, and they all go through the
// barrier, which the drain waits for. The control-plane users that exclusion.Admission lets
// create in every namespace (the publisher of kube-root-ca.crt, the service account
// controller, the workload controllers) write outside the barrier: a CREATE of theirs
// admitted before the namespace started terminating can be stored after its collection was
// listed. What the first create is the namespace's own scaffolding, which the namespace
// controller removes; what the workload controllers create names a root as owner by UID, and
// is removed with it (TestLateDependentOfARootIsRemoved).
func (v *Verifier) empty(ctx context.Context, resources []schema.GroupVersionResource, namespace string) error {
	objects, err := v.list(ctx, resources, namespace)
	if err != nil {
		return err
	}
	var remaining []string
	for _, o := range objects {
		if o.GetObjectKind().GroupVersionKind().Group == rbacv1.GroupName && o.resource == "rolebindings" && o.GetName() == HoldName {
			continue
		}
		if isParameter(o.GetObjectKind().GroupVersionKind().Group, o.resource, o.GetName()) {
			continue
		}
		remaining = append(remaining, o.resource+"/"+o.GetName())
	}
	if len(remaining) > 0 {
		sort.Strings(remaining)
		return fmt.Errorf("%w: namespace %s holds %s", ErrNotAbsent, namespace, strings.Join(remaining, ", "))
	}
	return nil
}

// isParameter reports whether an object is the namespace's CellEnvironment, the delivery
// policies' parameter.
func isParameter(group, resource, name string) bool {
	return group == loopruntimev1.GroupVersion.Group && resource == "cellenvironments" && name == loopruntimev1.CellEnvironmentParameterName
}

// Owner names an object as its dependents' owner references do. With a UID, a reference
// with that UID names it. Without one (the UID was never recorded), any reference to an
// object of the same group and name does: more than the owner, never less.
type Owner struct {
	UID   types.UID
	Group string
	Name  string
}

func (o Owner) namedBy(ref metav1.OwnerReference) bool {
	if o.UID != "" {
		return ref.UID == o.UID
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err != nil || gv.Group == o.Group && ref.Name == o.Name
}

// Owned lists the objects of a namespace that name owner in their owner references, from a
// complete listing of the namespace: every resource discovery serves and every recorded one,
// which is listed even when discovery leaves it out.
func (v *Verifier) Owned(ctx context.Context, namespace string, owner Owner, recorded []schema.GroupVersionResource) ([]string, error) {
	resources, err := v.resources(recorded)
	if err != nil {
		return nil, err
	}
	objects, err := v.list(ctx, resources, namespace)
	if err != nil {
		return nil, err
	}
	var owned []string
	for _, o := range objects {
		for _, ref := range o.GetOwnerReferences() {
			if owner.namedBy(ref) {
				owned = append(owned, o.resource+"/"+o.GetName())
			}
		}
	}
	sort.Strings(owned)
	return owned, nil
}

// Inventory lists, before the namespace is deleted, every object of a namespace of the
// environment through its hold: every resource discovery serves and every recorded one. A
// namespace without the operator's hold, or a listing that is incomplete, returns an error:
// the operator lists a namespace only through its hold, and a namespace deleted without one
// can never be proved empty (Verify). The hold itself is left out of the answer.
func (v *Verifier) Inventory(ctx context.Context, namespace string, recorded []schema.GroupVersionResource) ([]string, error) {
	hold := &rbacv1.RoleBinding{}
	if err := v.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: HoldName}, hold); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: namespace %s has no hold", ErrNotHeld, namespace)
		}
		return nil, fmt.Errorf("read the hold of %s: %w", namespace, err)
	}
	if err := held(hold); err != nil {
		return nil, err
	}
	resources, err := v.resources(recorded)
	if err != nil {
		return nil, err
	}
	objects, err := v.list(ctx, resources, namespace)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(objects))
	for _, o := range objects {
		if o.GetObjectKind().GroupVersionKind().Group == rbacv1.GroupName && o.resource == "rolebindings" && o.GetName() == HoldName {
			continue
		}
		out = append(out, o.resource+"/"+o.GetName())
	}
	sort.Strings(out)
	return out, nil
}

type listed struct {
	unstructured.Unstructured
	resource string
}

// list lists every resource in a namespace. Any failure, or a listing cut into pages, makes
// the listing incomplete.
func (v *Verifier) list(ctx context.Context, resources []schema.GroupVersionResource, namespace string) ([]listed, error) {
	var out []listed
	for _, gvr := range resources {
		list, err := v.Dynamic.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("%w: list %s in %s: %w", ErrIncompleteListing, gvr, namespace, err)
		}
		if list.GetContinue() != "" {
			return nil, fmt.Errorf("%w: the listing of %s in %s came in pages", ErrIncompleteListing, gvr, namespace)
		}
		for _, item := range list.Items {
			out = append(out, listed{Unstructured: item, resource: gvr.Resource})
		}
	}
	return out, nil
}

// resources returns every namespaced resource the API serves that can be listed, in its
// preferred version, and the recorded ones. A group that fails discovery, or a discovery
// without the core group, makes the answer incomplete.
func (v *Verifier) resources(recorded []schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	lists, err := v.Discovery.ServerPreferredNamespacedResources()
	if discovery.IsGroupDiscoveryFailedError(err) {
		return nil, fmt.Errorf("%w: %w", ErrIncompleteListing, err)
	}
	if err != nil {
		return nil, fmt.Errorf("discover the namespaced resources: %w", err)
	}
	out := append([]schema.GroupVersionResource{}, recorded...)
	core := false
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			return nil, fmt.Errorf("discovery returned group version %q: %w", l.GroupVersion, err)
		}
		core = core || gv.Group == ""
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Verbs, "list") {
				continue
			}
			if gvr := gv.WithResource(r.Name); !slices.Contains(out, gvr) {
				out = append(out, gvr)
			}
		}
	}
	if !core {
		return nil, fmt.Errorf("%w: discovery returned no core resource", ErrIncompleteListing)
	}
	return out, nil
}
