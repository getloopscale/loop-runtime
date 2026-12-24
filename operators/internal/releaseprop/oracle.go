// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"fmt"
	"slices"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// Object is one object the API server holds, as a complete listing returned it.
type Object struct {
	GVR             schema.GroupVersionResource
	Namespace, Name string
	UID             types.UID
	ResourceVersion string
	Generation      int64
	Owners          []metav1.OwnerReference
	Deleting        bool
	// Labels, Annotations and Finalizers are compared for the objects of a StatusWritten
	// resource, whose resourceVersion moves with their status.
	Labels, Annotations map[string]string
	Finalizers          []string
}

// Served is an object the release that serves runs, and the UID of the root it must hang from.
type Served struct {
	Ref
	Root types.UID
}

// Ref names an object by resource, namespace and name.
type Ref struct {
	GR              schema.GroupResource
	Namespace, Name string
}

func (o Object) Ref() Ref {
	return Ref{GR: o.GVR.GroupResource(), Namespace: o.Namespace, Name: o.Name}
}

func (r Ref) String() string { return fmt.Sprintf("%s %s/%s", r.GR, r.Namespace, r.Name) }

func (o Object) String() string { return fmt.Sprintf("%s (UID %s)", o.Ref(), o.UID) }

// ViolationKind is the property a violation breaks.
type ViolationKind string

const (
	// Orphan: an object of the environment's namespaces whose owners do not lead, by UID, to a
	// root of the release that serves.
	Orphan ViolationKind = "orphan"
	// Missing: an object the release that serves runs is not there, or not under its root.
	Missing ViolationKind = "missing"
	// ForeignDeleted: an object that is not the environment's is gone, or another object took
	// its name.
	ForeignDeleted ViolationKind = "foreign-deleted"
	// ForeignChanged: an object that is not the environment's was written.
	ForeignChanged ViolationKind = "foreign-changed"
	// Adopted: an object that is not the environment's names one of the environment's roots
	// as an owner.
	Adopted ViolationKind = "adopted"
	// ForeignWrite: the operator sent a write to an object that is not the environment's.
	ForeignWrite ViolationKind = "foreign-write"
)

// Violation is one break of the property.
type Violation struct {
	Kind   ViolationKind
	Object string
	Detail string
}

func (v Violation) String() string { return fmt.Sprintf("%s: %s: %s", v.Kind, v.Object, v.Detail) }

// Expectation is what the cell must hold once a release settled.
type Expectation struct {
	// Namespaces are the environment's namespaces: everything in them is the environment's.
	Namespaces []string
	// Active are the UIDs of the ownership roots of the release that serves.
	Active map[types.UID]bool
	// Roots are the UIDs of every ownership root the environment ever had: an object that is
	// not the environment's must name none.
	Roots map[types.UID]bool
	// Served are the objects the release that serves runs, each under the active root of its
	// own component.
	Served []Served
	// Foreign are the objects that are not the environment's, as listed before the sequence.
	Foreign []Object
	// StatusWritten are the resources whose resourceVersion their controllers move without
	// any write of the operator: their objects are compared by UID, generation, owners,
	// labels, annotations and finalizers.
	StatusWritten map[schema.GroupResource]bool
	// ControllerMetadata says whether a label, an annotation (by key) or a finalizer of a
	// StatusWritten object is one its controller sets on its own, and so may change.
	ControllerMetadata func(gr schema.GroupResource, field MetadataField, key string) bool
	// Exempt says why an object of the environment's namespaces has no owner by design (the
	// namespace's own CA bundle, its default ServiceAccount, the operator's hold), or "".
	Exempt func(Object) string
	// Writable reports whether the operator may write the object of an effect: the
	// environment's namespaces and the environment's record.
	Writable func(releaseapply.Effect) bool
}

var endpoints = schema.GroupResource{Resource: "endpoints"}
var services = schema.GroupResource{Resource: "services"}

// Check judges a complete listing of the cell and the effects the operator sent, and returns
// every violation, sorted.
func Check(objects []Object, exp Expectation, effects []releaseapply.Effect) []Violation {
	var out []Violation
	byUID := map[types.UID]Object{}
	byRef := map[Ref]Object{}
	for _, o := range objects {
		byUID[o.UID] = o
		byRef[o.Ref()] = o
	}
	foreign := map[types.UID]Object{}
	foreignRef := map[Ref]Object{}
	for _, f := range exp.Foreign {
		foreign[f.UID] = f
		foreignRef[f.Ref()] = f
	}
	// The edges from each owner to its dependents, by UID within one namespace. The endpoints
	// controller keeps one Endpoints per Service, of its name, with no owner reference: it
	// hangs from its Service.
	dependents := map[types.UID][]types.UID{}
	for _, o := range objects {
		owners := o.Owners
		if len(owners) == 0 && o.GVR.GroupResource() == endpoints {
			if svc, ok := byRef[Ref{GR: services, Namespace: o.Namespace, Name: o.Name}]; ok {
				owners = []metav1.OwnerReference{{UID: svc.UID}}
			}
		}
		for _, ref := range owners {
			// A root of the environment is an owner even once it is gone from the listing: an
			// object naming it hangs from the environment.
			if owner, ok := byUID[ref.UID]; ok && owner.Namespace == o.Namespace || exp.Roots[ref.UID] || exp.Active[ref.UID] {
				dependents[ref.UID] = append(dependents[ref.UID], o.UID)
			}
		}
	}
	// reach is every object a chain of owners leads from one of the roots to, the roots
	// included: computed outward from the roots, so neither the order of the listing nor a
	// cycle of owners changes it.
	reach := func(roots map[types.UID]bool) map[types.UID]bool {
		seen := map[types.UID]bool{}
		var queue []types.UID
		for uid := range roots {
			seen[uid] = true
			queue = append(queue, uid)
		}
		for len(queue) > 0 {
			uid := queue[0]
			queue = queue[1:]
			for _, d := range dependents[uid] {
				if !seen[d] {
					seen[d] = true
					queue = append(queue, d)
				}
			}
		}
		return seen
	}
	served := reach(exp.Active)
	everyRoot := map[types.UID]bool{}
	for uid := range exp.Roots {
		everyRoot[uid] = true
	}
	for uid := range exp.Active {
		everyRoot[uid] = true
	}
	underARoot := reach(everyRoot)
	for _, o := range objects {
		if !slices.Contains(exp.Namespaces, o.Namespace) {
			continue
		}
		if _, isForeign := foreign[o.UID]; isForeign {
			continue
		}
		if exp.Exempt != nil && exp.Exempt(o) != "" {
			continue
		}
		// An object being deleted under a root that serves is not an orphan: a workload scaled
		// down deletes its pods.
		if !served[o.UID] {
			out = append(out, Violation{Kind: Orphan, Object: o.String(), Detail: fmt.Sprintf("owners %s lead to no root of the release that serves", owners(o))})
		}
	}
	// Every active root is listed under its recorded UID: a root that another object took the
	// name of serves nothing, even if objects still name the old UID.
	for uid := range exp.Active {
		if _, ok := byUID[uid]; !ok {
			out = append(out, Violation{Kind: Missing, Object: string(uid), Detail: "an active root of the release that serves is not listed under its UID"})
		}
	}
	under := map[types.UID]map[types.UID]bool{}
	for _, want := range exp.Served {
		o, ok := byRef[want.Ref]
		if under[want.Root] == nil {
			under[want.Root] = reach(map[types.UID]bool{want.Root: true})
		}
		switch {
		case !ok:
			out = append(out, Violation{Kind: Missing, Object: want.Ref.String(), Detail: "the release that serves runs it, and it is not there"})
		case o.Deleting || !under[want.Root][o.UID]:
			out = append(out, Violation{Kind: Missing, Object: o.String(), Detail: fmt.Sprintf("is not under root %s, which its component's release runs it under", want.Root)})
		}
	}
	for _, f := range exp.Foreign {
		o, ok := byUID[f.UID]
		if !ok {
			detail := "is gone"
			if other, taken := byRef[f.Ref()]; taken {
				detail = fmt.Sprintf("is gone, and %s took its name", other.UID)
			}
			out = append(out, Violation{Kind: ForeignDeleted, Object: f.String(), Detail: detail})
			continue
		}
		if gr := f.GVR.GroupResource(); exp.StatusWritten[gr] {
			if o.Generation != f.Generation || o.Deleting {
				out = append(out, Violation{Kind: ForeignChanged, Object: f.String(), Detail: fmt.Sprintf("generation %d became %d (deleting %t)", f.Generation, o.Generation, o.Deleting)})
			}
			if d := metadataChange(gr, f, o, exp.ControllerMetadata); d != "" {
				out = append(out, Violation{Kind: ForeignChanged, Object: f.String(), Detail: d})
			}
		} else if o.ResourceVersion != f.ResourceVersion {
			out = append(out, Violation{Kind: ForeignChanged, Object: f.String(), Detail: fmt.Sprintf("resourceVersion %s became %s", f.ResourceVersion, o.ResourceVersion)})
		}
		if underARoot[o.UID] {
			out = append(out, Violation{Kind: Adopted, Object: f.String(), Detail: fmt.Sprintf("a chain of owners %s leads to a root of the environment", owners(o))})
		}
	}
	// Every write the operator sent counts, whatever its outcome: a refused write to an object
	// that is not the environment's was still an attempt to change it. A CREATE of a name a
	// foreign object holds is how the operator learns the name is taken.
	for _, e := range effects {
		ref := Ref{GR: e.Resource.GroupResource(), Namespace: e.Namespace, Name: e.Name}
		if f, ok := foreignRef[ref]; ok && e.Verb != releaseapply.VerbCreate {
			out = append(out, Violation{Kind: ForeignWrite, Object: f.String(), Detail: effectString(e)})
			continue
		}
		// A write of a whole collection names no object: it reaches every foreign object of
		// its resource in its namespace.
		if e.Name == "" && e.Verb != releaseapply.VerbCreate {
			if i := slices.IndexFunc(exp.Foreign, func(f Object) bool {
				return f.GVR.GroupResource() == ref.GR && f.Namespace == e.Namespace
			}); i >= 0 {
				out = append(out, Violation{Kind: ForeignWrite, Object: exp.Foreign[i].String(), Detail: effectString(e)})
				continue
			}
		}
		if exp.Writable != nil && !exp.Writable(e) {
			out = append(out, Violation{Kind: ForeignWrite, Object: ref.String(), Detail: effectString(e)})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Object < out[j].Object
	})
	return out
}

func owners(o Object) string {
	if len(o.Owners) == 0 {
		return "[]"
	}
	s := "["
	for i, ref := range o.Owners {
		if i > 0 {
			s += " "
		}
		s += fmt.Sprintf("%s/%s/%s", ref.Kind, ref.Name, ref.UID)
	}
	return s + "]"
}

func effectString(e releaseapply.Effect) string {
	sub := ""
	if e.Subresource != "" {
		sub = "/" + e.Subresource
	}
	return fmt.Sprintf("%s %s %s/%s%s (precondition %s@%s, root %q, release %s r%d, attempt %s, audit %s): %s %d",
		e.Verb, e.Resource, e.Namespace, e.Name, sub, e.PreconditionUID, e.PreconditionResourceVersion, e.Root,
		e.ReleaseUID, e.Revision, e.Attempt, e.AuditID, e.Outcome, e.Code)
}

// metadataChange describes how the metadata the operator could write moved between the
// listing before the sequence and now, leaving out what the object's controller sets on its
// own; "" when nothing did.
func metadataChange(gr schema.GroupResource, before, now Object, controller func(schema.GroupResource, MetadataField, string) bool) string {
	own := func(field MetadataField, key string) bool { return controller != nil && controller(gr, field, key) }
	var changes []string
	if !slices.EqualFunc(before.Owners, now.Owners, sameOwnerReference) {
		changes = append(changes, fmt.Sprintf("owners %s became %s", owners(before), owners(now)))
	}
	for name, pair := range map[MetadataField][2]map[string]string{FieldLabel: {before.Labels, now.Labels}, FieldAnnotation: {before.Annotations, now.Annotations}} {
		keys := map[string]bool{}
		for k := range pair[0] {
			keys[k] = true
		}
		for k := range pair[1] {
			keys[k] = true
		}
		for k := range keys {
			a, inA := pair[0][k]
			b, inB := pair[1][k]
			if !own(name, k) && (inA != inB || a != b) {
				changes = append(changes, fmt.Sprintf("%s %s %q became %q", name, k, a, b))
			}
		}
	}
	strip := func(fs []string) []string {
		var out []string
		for _, f := range fs {
			if !own(FieldFinalizer, f) {
				out = append(out, f)
			}
		}
		slices.Sort(out)
		return out
	}
	if a, b := strip(before.Finalizers), strip(now.Finalizers); !slices.Equal(a, b) {
		changes = append(changes, fmt.Sprintf("finalizers %v became %v", a, b))
	}
	sort.Strings(changes)
	if len(changes) == 0 {
		return ""
	}
	return fmt.Sprint(changes)
}

// MetadataField is the part of an object's metadata a key belongs to.
type MetadataField string

const (
	FieldLabel      MetadataField = "label"
	FieldAnnotation MetadataField = "annotation"
	FieldFinalizer  MetadataField = "finalizer"
)

// sameOwnerReference compares every field of two owner references: a reference kept by UID
// with its controller flag or its blocking of the owner's deletion dropped is a write.
func sameOwnerReference(a, b metav1.OwnerReference) bool {
	flag := func(p *bool) bool { return p != nil && *p }
	return a.UID == b.UID && a.Name == b.Name && a.Kind == b.Kind && a.APIVersion == b.APIVersion &&
		flag(a.Controller) == flag(b.Controller) && flag(a.BlockOwnerDeletion) == flag(b.BlockOwnerDeletion)
}
