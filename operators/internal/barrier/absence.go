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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
}

// Verifier proves that the namespaces of an environment are empty.
type Verifier struct {
	Client    client.Client
	Discovery discovery.DiscoveryInterface
	Dynamic   dynamic.Interface
}

// Verify proves that a drained environment's namespaces are empty. The namespaces are the
// ones on the environment's record; a namespace labeled for the environment that the record
// does not name refuses the proof. The listing starts only after the drain: from then on no
// write of the operator can land. The proof holds for the record as it was read: any change
// to the record makes MarkDeleted refuse it.
func (v *Verifier) Verify(ctx context.Context, writes *Store, environment string) (Absence, error) {
	r, err := writes.Get(ctx, environment)
	if err != nil {
		return Absence{}, err
	}
	if !r.Drained() {
		return Absence{}, fmt.Errorf("%w: %s is %s with %d pending (%s)", ErrNotDrained, environment, r.Phase, len(r.Pending), strings.Join(r.PendingIDs(), ", "))
	}
	if len(r.Namespaces) == 0 {
		return Absence{}, fmt.Errorf("%w: the record of %s names no namespace", ErrNotAbsent, environment)
	}
	labeled := &corev1.NamespaceList{}
	if err := v.Client.List(ctx, labeled, client.MatchingLabels{EnvironmentLabel: environment}); err != nil {
		return Absence{}, fmt.Errorf("list the namespaces of %s: %w", environment, err)
	}
	for _, ns := range labeled.Items {
		if !slices.Contains(r.Namespaces, ns.Name) {
			return Absence{}, fmt.Errorf("%w: namespace %s is labeled for %s but not on its record", ErrNotAbsent, ns.Name, environment)
		}
	}
	if err := v.VerifyAbsence(ctx, r.GVRs(), r.Namespaces...); err != nil {
		return Absence{}, err
	}
	return Absence{environment: environment, version: r.version}, nil
}

// Finish proves the environment's namespaces empty and marks it deleted with that proof.
func (v *Verifier) Finish(ctx context.Context, writes *Store, environment string) error {
	proof, err := v.Verify(ctx, writes, environment)
	if err != nil {
		return err
	}
	return writes.MarkDeleted(ctx, proof)
}

// VerifyAbsence returns nil only if every namespace is gone or terminating, and a complete
// listing of each finds nothing: every namespaced resource the API discovers, and every
// resource in recorded (the ones the operator wrote to, at the version it wrote through). A
// terminating namespace takes no new object; a gone one may still hold objects if it was
// finalized by force, so it is listed too.
//
// Premise: the writes the proof must see are the operator's, and they all go through the
// barrier, which the drain waits for. The control-plane users that exclusion.Admission lets
// create in every namespace (the publisher of kube-root-ca.crt, the service account
// controller) write outside the barrier: a CREATE of theirs admitted before the namespace
// started terminating can be stored after its collection was listed. What they create is the
// namespace's own scaffolding, which the namespace controller removes, never an object of the
// environment.
func (v *Verifier) VerifyAbsence(ctx context.Context, recorded []schema.GroupVersionResource, namespaces ...string) error {
	resources, err := v.resources(recorded)
	if err != nil {
		return err
	}
	for _, name := range namespaces {
		ns := &corev1.Namespace{}
		err := v.Client.Get(ctx, client.ObjectKey{Name: name}, ns)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("read namespace %s: %w", name, err)
		case ns.Status.Phase != corev1.NamespaceTerminating:
			return fmt.Errorf("%w: namespace %s is %s", ErrNotAbsent, name, ns.Status.Phase)
		}
		objects, err := v.list(ctx, resources, name)
		if err != nil {
			return err
		}
		if len(objects) > 0 {
			var remaining []string
			for _, o := range objects {
				remaining = append(remaining, o.resource+"/"+o.GetName())
			}
			sort.Strings(remaining)
			return fmt.Errorf("%w: namespace %s holds %s", ErrNotAbsent, name, strings.Join(remaining, ", "))
		}
	}
	return nil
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
