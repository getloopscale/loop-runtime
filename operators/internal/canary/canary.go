// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// GenerationAnnotation is set on a weighted object, when the operator creates it, to the
// recovery generation it is created for.
const GenerationAnnotation = "runtime.getloopscale.com/canary-generation"

// TraefikService is the kind of the weighted object.
var TraefikService = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TraefikService"}

// Promotion names the objects of one promotion, all in Namespace: the weighted object Name,
// and the Services of the confirmed and the candidate Deployments, on Port.
type Promotion struct {
	Namespace string
	Name      string
	Confirmed string
	Candidate string
	Port      int64
}

// Weights are the weights of step on each Service, by Service name.
func (p Promotion) Weights(step int) map[string]int64 {
	return map[string]int64{p.Confirmed: 100 - Steps[step], p.Candidate: Steps[step]}
}

// Errors of the canary.
var (
	// ErrStaleLeader: the caller's generation is not the record's, or the environment is not
	// open.
	ErrStaleLeader = errors.New("canary: the leader generation is not the current one")
	// ErrNotServed: a router does not serve the step yet; Reconcile verifies again on the next
	// call.
	ErrNotServed = errors.New("canary: the routers do not serve the step yet")
)

// Routers tells whether every router serves the weights of a TraefikService.
type Routers interface {
	// ServesWeights returns nil when every router serves TraefikService namespace/name with
	// exactly weights, by Service name.
	ServesWeights(ctx context.Context, namespace, name string, weights map[string]int64) error
}

// Canary drives one promotion. Its state lives in the environment's barrier record, so a new
// process, or a new leader, goes on from the last write that landed.
type Canary struct {
	// Writer sends the operator's writes through the barrier; Writer.Generation is the
	// leader generation every state change is conditional on.
	Writer *barrier.Writer
	// Reader reads from the API server, never from a cache.
	Reader    client.Reader
	Routers   Routers
	Promotion Promotion
}

// key is the key of the barrier record that holds the promotion's state. The record is a
// ConfigMap, whose keys allow letters, digits, '-', '_' and '.': a namespace and a name are
// DNS labels or subdomains, so the dots keep the key unique.
func (c *Canary) key() string { return "canary." + c.Promotion.Namespace + "." + c.Promotion.Name }

// State reads the promotion's state; ok is false before Start.
func (c *Canary) State(ctx context.Context) (State, bool, error) {
	b, err := c.Writer.Record.Get(ctx, c.Writer.Environment)
	if err != nil {
		return State{}, false, err
	}
	return c.stateOf(b.Extra)
}

func (c *Canary) stateOf(extra map[string]string) (State, bool, error) {
	v, ok := extra[c.key()]
	if !ok {
		return State{}, false, nil
	}
	var s State
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return State{}, false, fmt.Errorf("canary: the state of %s: %w", c.key(), err)
	}
	return s, true, nil
}

// change writes the state change computes from the state read, on condition that the record
// did not change since the read and that the caller still leads; on a conflict it reads and
// computes again, so a change between a decision and its commit is decided again.
func (c *Canary) change(ctx context.Context, compute func(s State, ok bool) (State, error)) error {
	return c.Writer.Record.ChangeExtra(ctx, c.Writer.Environment, func(b barrier.Record, extra map[string]string) (bool, error) {
		if b.Generation != c.Writer.Generation || b.Phase != barrier.PhaseOpen {
			return false, fmt.Errorf("%w: generation %d on a record of generation %d, %s", ErrStaleLeader, c.Writer.Generation, b.Generation, b.Phase)
		}
		s, ok, err := c.stateOf(extra)
		if err != nil {
			return false, err
		}
		n, err := compute(s, ok)
		if err != nil {
			return false, err
		}
		v, err := json.Marshal(n)
		if err != nil {
			return false, err
		}
		extra[c.key()] = string(v)
		return true, nil
	})
}

// Start records a promotion that has not started yet; a started one is left as it is.
func (c *Canary) Start(ctx context.Context) error {
	return c.change(ctx, func(s State, ok bool) (State, error) {
		if ok {
			return s, nil
		}
		return Started(), nil
	})
}

// read reads the weighted object from the API server; nil when it is absent.
func (c *Canary) read(ctx context.Context) (*unstructured.Unstructured, Observation, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(TraefikService)
	err := c.Reader.Get(ctx, client.ObjectKey{Namespace: c.Promotion.Namespace, Name: c.Promotion.Name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, Observation{Step: -1}, nil
	}
	if err != nil {
		return nil, Observation{}, fmt.Errorf("canary: read TraefikService %s/%s: %w", c.Promotion.Namespace, c.Promotion.Name, err)
	}
	o := Observation{Present: true, UID: obj.GetUID(), Step: c.stepOf(obj)}
	if g, err := strconv.ParseInt(obj.GetAnnotations()[GenerationAnnotation], 10, 64); err == nil {
		o.CreatedFor = g
	}
	return obj, o, nil
}

// stepOf is the step a weighted object publishes: its spec is only a weighted list of
// exactly the promotion's two Services, each on its port with only a name, a port and a
// weight, and the weights are a step's. Otherwise -1.
func (c *Canary) stepOf(obj *unstructured.Unstructured) int {
	spec, ok, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil || !ok || len(spec) != 1 {
		return -1
	}
	services, ok, err := unstructured.NestedSlice(obj.Object, "spec", "weighted", "services")
	if err != nil || !ok || len(services) != 2 || len(spec["weighted"].(map[string]any)) != 1 {
		return -1
	}
	got := map[string]int64{}
	for _, item := range services {
		m, ok := item.(map[string]any)
		if !ok || len(m) != 3 {
			return -1
		}
		name, _ := m["name"].(string)
		port, okPort := m["port"].(int64)
		weight, okWeight := m["weight"].(int64)
		if !okPort || !okWeight || port != c.Promotion.Port {
			return -1
		}
		got[name] = weight
	}
	for step := range Steps {
		if maps.Equal(got, c.Promotion.Weights(step)) {
			return step
		}
	}
	return -1
}

// setWeights sets the weighted services of obj to the weights of step.
func (c *Canary) setWeights(obj *unstructured.Unstructured, step int) {
	w := c.Promotion.Weights(step)
	obj.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{
		map[string]any{"name": c.Promotion.Confirmed, "port": c.Promotion.Port, "weight": w[c.Promotion.Confirmed]},
		map[string]any{"name": c.Promotion.Candidate, "port": c.Promotion.Port, "weight": w[c.Promotion.Candidate]},
	}}}
}

// Reconcile reads the state and the weighted object, takes the next decision and carries it
// out: at most one write to the cluster or one change of the state. It returns the decision.
// A Verify whose routers do not serve the step yet returns ErrNotServed and changes nothing.
func (c *Canary) Reconcile(ctx context.Context) (Decision, error) {
	s, ok, err := c.State(ctx)
	if err != nil {
		return Decision{}, err
	}
	if !ok {
		return Decision{}, errors.New("canary: the promotion has not started")
	}
	obj, o, err := c.read(ctx)
	if err != nil {
		return Decision{}, err
	}
	d := Next(s, o)
	switch d.Kind {
	case Wait:
		return d, nil
	case RecordLoss:
		err = c.change(ctx, func(cur State, _ bool) (State, error) {
			if cur.Generation != s.Generation || cur.WeightedUID != s.WeightedUID {
				return cur, nil
			}
			return cur.Lost(), nil
		})
	case Create:
		fresh := &unstructured.Unstructured{}
		fresh.SetGroupVersionKind(TraefikService)
		fresh.SetNamespace(c.Promotion.Namespace)
		fresh.SetName(c.Promotion.Name)
		fresh.SetAnnotations(map[string]string{GenerationAnnotation: strconv.FormatInt(s.Generation, 10)})
		c.setWeights(fresh, 0)
		_, err = c.Writer.Create(ctx, fresh)
	case Bind:
		err = c.change(ctx, func(cur State, _ bool) (State, error) {
			if cur.Generation != s.Generation || cur.WeightedUID != "" {
				return cur, nil
			}
			return cur.Bound(d.UID), nil
		})
	case Remove:
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		err = c.Writer.Client.Delete(ctx, obj, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		if apierrors.IsNotFound(err) {
			err = nil
		}
	case Publish:
		c.setWeights(obj, d.Step)
		_, err = c.Writer.Update(ctx, obj)
	case Verify:
		err = c.verify(ctx, s, o, d.Step)
	case Resume:
		err = c.change(ctx, func(cur State, _ bool) (State, error) {
			if cur != s {
				return cur, nil
			}
			return cur.Resumed(), nil
		})
	case Complete:
		err = c.change(ctx, func(cur State, _ bool) (State, error) {
			if cur != s {
				return cur, nil
			}
			return cur.Completed(), nil
		})
	}
	if err != nil {
		return d, fmt.Errorf("canary %s/%s: %s: %w", c.Promotion.Namespace, c.Promotion.Name, d, err)
	}
	return d, nil
}

// verify checks that every router serves step of the bound object, reads the object again,
// and certifies the step on the evidence. The state is certified on condition that it is
// still the one the routers were read for.
func (c *Canary) verify(ctx context.Context, s State, o Observation, step int) error {
	if err := c.Routers.ServesWeights(ctx, c.Promotion.Namespace, c.Promotion.Name, c.Promotion.Weights(step)); err != nil {
		return fmt.Errorf("%w: %w", ErrNotServed, err)
	}
	e := Evidence{Generation: s.Generation, UID: o.UID, Step: step}
	_, after, err := c.read(ctx)
	if err != nil {
		return err
	}
	return c.change(ctx, func(cur State, _ bool) (State, error) {
		if cur.Generation != s.Generation || cur.WeightedUID != s.WeightedUID {
			return cur, nil
		}
		return cur.Certified(e, after)
	})
}
