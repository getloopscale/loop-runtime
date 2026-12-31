// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The fenced DELETE of a root's dependent (#1710).
//
// A DELETE carries no field manager, so the admission cannot tell which leader sent it, nor
// fence it on a generation the way it fences a CREATE or an UPDATE. The decision is fenced
// instead, as the canary fences the removal of its weighted object: the operator puts the
// object's UID on record (Store.Condemn), by a conditional update of the record that checks
// the phase and the generation, and only then sends the DELETE, conditional on the UID and the
// resourceVersion of the read it checked the owner on. A UID is never given to another object,
// so a DELETE that lands late, a stale leader's among them, removes only an object the record
// already gave up. What keeps a newer leader from depending on such an object is that no apply
// keeps a condemned UID (ErrCondemned): a leader that finds one finishes its deletion first
// (Writer.FinishCondemned), and creates the object again if its revision declares it. The
// entry leaves the record only once a listing at the object's exact resource proves the UID
// gone: a lost answer leaves it, and the next FinishCondemned sends the DELETE again.

// Condemned is an object the operator decided to delete: the resource, namespace, name and UID
// it read, and the owner whose dependent it was when the decision was taken.
type Condemned struct {
	Group     string    `json:"group"`
	Version   string    `json:"version"`
	Resource  string    `json:"resource"`
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	// Owner is the UID of the controller owner the object named when it was condemned. Every
	// DELETE of it is sent only on a read where it still names that owner.
	Owner types.UID `json:"owner"`
	// Foreground deletes it in the foreground: it stays, with a deletionTimestamp, until the
	// garbage collector removed its own dependents (the HPA of a ScaledObject).
	Foreground bool `json:"foreground,omitempty"`
	// Untrusted is a condemnation an operator from before condemnations may have overridden
	// by keeping the object (Store.Advance): its DELETE is never sent again, and it waits only
	// for a deletion already under way (a deletionTimestamp) to end.
	Untrusted bool `json:"untrusted,omitempty"`
}

// GVR is the exact resource the object was read at.
func (c Condemned) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: c.Group, Version: c.Version, Resource: c.Resource}
}

// ErrCondemned is an apply refused because the live object's UID is condemned: its DELETE is
// decided on record and may land at any time. The object is deleted first, and created again.
var ErrCondemned = errors.New("barrier: the object's UID is condemned on record")

// ErrNotDependent is a DELETE refused because the object does not name, as its controller
// owner, the owner the decision was taken for: the barrier deletes only a root's dependents.
var ErrNotDependent = errors.New("barrier: the object is not a dependent of the owner named")

// Condemn puts c on record, on condition that the environment is open, generation is the
// current one and c is in a namespace of the environment, all on the record read by the update
// that adds it. Condemning a UID on record already changes nothing.
func (s *Store) Condemn(ctx context.Context, environment string, generation int64, c Condemned) error {
	if c.UID == "" || c.Owner == "" || c.Name == "" || c.Resource == "" || c.Version == "" {
		return fmt.Errorf("barrier: a condemned object needs its resource, name, UID and owner, got %+v", c)
	}
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if r.Phase != PhaseOpen {
			return false, fmt.Errorf("%w: %s is %s", ErrClosed, environment, r.Phase)
		}
		if generation != r.Generation {
			return false, fmt.Errorf("%w: condemnation of generation %d, current %d", ErrStaleGeneration, generation, r.Generation)
		}
		if !slices.Contains(r.Namespaces, c.Namespace) {
			return false, fmt.Errorf("%w: %q is not a namespace of %s", ErrOutsideEnvironment, c.Namespace, environment)
		}
		if prev, ok := r.Condemned[c.UID]; ok && !prev.Untrusted {
			if prev != c {
				return false, fmt.Errorf("barrier: UID %s is condemned on record as %+v, not %+v", c.UID, prev, c)
			}
			return false, nil
		}
		if r.Condemned == nil {
			r.Condemned = map[types.UID]Condemned{}
		}
		r.Condemned[c.UID] = c
		r.CondemnedGeneration = generation
		return true, nil
	})
}

// clear drops a condemned UID from the record, on a listing that proved it gone. Any generation
// may: the evidence is about the UID, never reused, not about who reads it.
func (s *Store) clear(ctx context.Context, environment string, uid types.UID) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if _, ok := r.Condemned[uid]; !ok {
			return false, nil
		}
		delete(r.Condemned, uid)
		return true, nil
	})
}

// CondemnedUIDs returns the condemned UIDs, sorted.
func (r Record) CondemnedUIDs() []types.UID {
	out := make([]types.UID, 0, len(r.Condemned))
	for uid := range r.Condemned {
		out = append(out, uid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// DeleteOption changes what Delete does.
type DeleteOption func(*Condemned)

// Foreground makes the DELETE wait, with the object kept, for its own dependents.
func Foreground() DeleteOption { return func(c *Condemned) { c.Foreground = true } }

// Delete decides the deletion of live, a dependent of owner read from the API server, and
// sends it: the UID goes on record first (Store.Condemn), then the DELETE, conditional on the
// UID and resourceVersion live carries. It returns true once a listing proved the object gone,
// false while it still exists (terminating, or its DELETE refused because it moved): a later
// FinishCondemned, which runs before every write of the environment, ends it. live must name
// owner as its controller owner (ErrNotDependent).
func (w *Writer) Delete(ctx context.Context, live *unstructured.Unstructured, owner types.UID, opts ...DeleteOption) (bool, error) {
	if !controlledBy(live, owner) {
		return false, fmt.Errorf("%w: %s %s/%s does not name %s as its controller", ErrNotDependent, live.GetKind(), live.GetNamespace(), live.GetName(), owner)
	}
	gvk := live.GroupVersionKind()
	mapping, err := w.Client.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, fmt.Errorf("the resource of %s: %w", gvk, err)
	}
	c := Condemned{Group: mapping.Resource.Group, Version: mapping.Resource.Version, Resource: mapping.Resource.Resource,
		Namespace: live.GetNamespace(), Name: live.GetName(), UID: live.GetUID(), Owner: owner}
	for _, opt := range opts {
		opt(&c)
	}
	if err := w.Record.Condemn(ctx, w.Environment, w.Generation, c); err != nil {
		return false, err
	}
	if err := w.sendDelete(ctx, c, live); err != nil {
		return false, err
	}
	return w.finish(ctx, c)
}

// FinishCondemned ends the deletion of every UID the record condemns, a decision of this
// generation or of an older one: a UID a listing proves gone leaves the record, and an object
// still there takes its DELETE again, on the read of the listing. It returns the objects still
// there. A caller writes nothing on a root while one of its dependents is condemned and there.
// Only the current generation finishes (ErrStaleGeneration): a later leader may be an operator
// from before condemnations that kept the object, and its successor marks them untrusted
// (Advance). The generation is read once, before the DELETEs: a leader paused after that read
// can still send one, which lands if that operator kept the object unchanged.
func (w *Writer) FinishCondemned(ctx context.Context) ([]Condemned, error) {
	r, err := w.Record.Get(ctx, w.Environment)
	if err != nil {
		return nil, err
	}
	if r.Generation != w.Generation {
		return nil, fmt.Errorf("%w: generation %d finishes no condemnation under generation %d", ErrStaleGeneration, w.Generation, r.Generation)
	}
	var left []Condemned
	for _, uid := range r.CondemnedUIDs() {
		c := r.Condemned[uid]
		gone, err := w.finish(ctx, c)
		if errors.Is(err, ErrNotDependent) {
			// No longer the root's: finish released it, and nothing of ours is left to wait for.
			continue
		}
		if err != nil {
			return nil, err
		}
		if !gone {
			left = append(left, c)
		}
	}
	return left, nil
}

// finish lists c at its exact resource: absent, or another UID under the name, clears it;
// present and not terminating takes the DELETE again, on that read, and is listed once more.
// It reports whether nothing of c is left to wait for: the object gone, or an untrusted
// condemnation of an object no deletion is under way for, released. An object that no longer names c's owner as its controller is
// released from the record, with ErrNotDependent: another actor took it, the DELETE of any read
// before cannot land on its resourceVersion, and no apply keeps an object another owner
// controls, so a condemnation that waited for it would hold every write of the environment for
// good.
func (w *Writer) finish(ctx context.Context, c Condemned) (bool, error) {
	for try := 0; ; try++ {
		live, err := w.condemnedLive(ctx, c)
		if err != nil {
			return false, err
		}
		if live == nil {
			return true, w.Record.clear(ctx, w.Environment, c.UID)
		}
		if !controlledBy(live, c.Owner) {
			if err := w.Record.clear(ctx, w.Environment, c.UID); err != nil {
				return false, err
			}
			return false, fmt.Errorf("%w: %s %s/%s no longer names %s as its controller; released from the record", ErrNotDependent, c.Resource, c.Namespace, c.Name, c.Owner)
		}
		if live.GetDeletionTimestamp() != nil || try > 0 {
			return false, nil
		}
		if c.Untrusted {
			// An operator from before condemnations may have kept it: a deletion not yet under
			// way is no longer decided, nothing of it is left to wait for, and a prune that
			// finds the object undeclared decides again.
			return true, w.Record.clear(ctx, w.Environment, c.UID)
		}
		if err := w.sendDelete(ctx, c, live); err != nil {
			return false, err
		}
	}
}

// condemnedLive is the object c names as a listing at its exact resource finds it, or nil when
// the listing proves its UID gone: no object under the name, or one of another UID.
func (w *Writer) condemnedLive(ctx context.Context, c Condemned) (*unstructured.Unstructured, error) {
	obs, err := w.observe(ctx, Attempt{Group: c.Group, Version: c.Version, Resource: c.Resource, Namespace: c.Namespace, Name: c.Name})
	if err != nil {
		return nil, err
	}
	if obs.unknown != "" {
		return nil, fmt.Errorf("the deletion of %s %s/%s cannot be read: %s", c.Resource, c.Namespace, c.Name, obs.unknown)
	}
	if obs.live == nil || obs.live.GetUID() != c.UID {
		return nil, nil
	}
	live, ok := obs.live.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("the listing of %s returned %T", c.Resource, obs.live)
	}
	return live, nil
}

// sendDelete sends the DELETE of c on the read live, which its caller checked names c's owner
// as its controller, on condition of live's UID and resourceVersion, so the object removed is
// the one checked. A precondition that fails (the object moved) or a 404 is no error: the next
// listing decides.
func (w *Writer) sendDelete(ctx context.Context, c Condemned, live *unstructured.Unstructured) error {
	if live.GetUID() != c.UID {
		return fmt.Errorf("barrier: the DELETE of UID %s was read on UID %s", c.UID, live.GetUID())
	}
	uid, rv := live.GetUID(), live.GetResourceVersion()
	opts := []client.DeleteOption{client.Preconditions{UID: &uid, ResourceVersion: &rv}}
	if c.Foreground {
		opts = append(opts, client.PropagationPolicy(metav1.DeletePropagationForeground))
	}
	err := w.Client.Delete(ctx, live, opts...)
	if err == nil || apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("delete %s %s/%s: %w", c.Resource, c.Namespace, c.Name, err)
}

// controlledBy reports whether obj names owner as its controller.
func controlledBy(obj metav1.Object, owner types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == owner && ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}
