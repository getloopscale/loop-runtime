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
	// Served are the objects the release that serves runs, each under an active root.
	Served []Ref
	// Foreign are the objects that are not the environment's, as listed before the sequence.
	Foreign []Object
	// StatusWritten are the resources whose resourceVersion their controllers move without
	// any write of the operator: their objects are compared by UID and generation.
	StatusWritten map[schema.GroupResource]bool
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
	served := map[types.UID]bool{}
	var serves func(o Object, seen map[types.UID]bool) bool
	serves = func(o Object, seen map[types.UID]bool) bool {
		if exp.Active[o.UID] {
			return true
		}
		if v, ok := served[o.UID]; ok {
			return v
		}
		if seen[o.UID] {
			return false
		}
		seen[o.UID] = true
		owners := o.Owners
		// The endpoints controller keeps one Endpoints per Service, of its name, with no owner
		// reference: it hangs from its Service.
		if len(owners) == 0 && o.GVR.GroupResource() == endpoints {
			if svc, ok := byRef[Ref{GR: services, Namespace: o.Namespace, Name: o.Name}]; ok {
				owners = []metav1.OwnerReference{{UID: svc.UID}}
			}
		}
		ok := false
		for _, ref := range owners {
			if owner, found := byUID[ref.UID]; found && owner.Namespace == o.Namespace && serves(owner, seen) {
				ok = true
				break
			}
		}
		served[o.UID] = ok
		return ok
	}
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
		if !serves(o, map[types.UID]bool{}) {
			out = append(out, Violation{Kind: Orphan, Object: o.String(), Detail: fmt.Sprintf("owners %s lead to no root of the release that serves", owners(o))})
		}
	}
	for _, ref := range exp.Served {
		o, ok := byRef[ref]
		switch {
		case !ok:
			out = append(out, Violation{Kind: Missing, Object: ref.String(), Detail: "the release that serves runs it, and it is not there"})
		case o.Deleting || !serves(o, map[types.UID]bool{}):
			out = append(out, Violation{Kind: Missing, Object: o.String(), Detail: "is not under a root of the release that serves"})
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
		if exp.StatusWritten[f.GVR.GroupResource()] {
			if o.Generation != f.Generation || o.Deleting {
				out = append(out, Violation{Kind: ForeignChanged, Object: f.String(), Detail: fmt.Sprintf("generation %d became %d (deleting %t)", f.Generation, o.Generation, o.Deleting)})
			}
		} else if o.ResourceVersion != f.ResourceVersion {
			out = append(out, Violation{Kind: ForeignChanged, Object: f.String(), Detail: fmt.Sprintf("resourceVersion %s became %s", f.ResourceVersion, o.ResourceVersion)})
		}
		for _, ref := range o.Owners {
			if exp.Roots[ref.UID] || exp.Active[ref.UID] {
				out = append(out, Violation{Kind: Adopted, Object: f.String(), Detail: fmt.Sprintf("names root %s/%s", ref.Name, ref.UID)})
			}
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
