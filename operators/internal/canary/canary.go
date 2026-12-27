// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// TraefikService is the kind of the weighted object.
var TraefikService = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TraefikService"}

// AnalysisRun is the kind of a step's analysis. The operator creates it and sets its spec; the
// Argo analysis controller runs it and writes the result in its status.
var AnalysisRun = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AnalysisRun"}

// Workload names the workload behind one of the promotion's Services: a Deployment in the
// cell, any kind the tests run.
type Workload struct {
	GVK  schema.GroupVersionKind
	Name string
}

// Promotion names the objects of one promotion, all in Namespace: the weighted object Name,
// the Services of the confirmed and the candidate workloads, on Port, the two workloads, and
// Rule, the match rule of the route that leads to the weighted object.
type Promotion struct {
	Namespace         string
	Name              string
	Confirmed         string
	Candidate         string
	Port              int64
	ConfirmedWorkload Workload
	CandidateWorkload Workload
	Rule              string
	// EntryPoint is the Traefik entry point the promoted traffic comes in by.
	EntryPoint string
	// Labels are set on the weighted object and on each AnalysisRun: the identity of the
	// tenant, project and environment the cell's admission requires on every object the
	// operator writes.
	Labels map[string]string
	// Steps are the candidate's weight at each step, in percent, strictly ascending from 0
	// to 100: step 0 sends every request to the confirmed Service, the last step every request
	// to the candidate (the canary root's steps, FromSnapshot).
	Steps []int64
	// Analysis is the spec of the AnalysisTemplate whose run judges each step the candidate
	// takes traffic in; the operator fills CandidateServiceArg. Nil when the promotion has no
	// analysis: a step is then certified on the routers' evidence alone.
	Analysis map[string]any
	// Continue is the hold an administrator continues with this revision of the promotion,
	// as the release status showed it; zero for none. Only the hold in force is continued,
	// once: a hold that came after it is not.
	Continue Hold
}

// Weights are the weights of step on each Service, by Service name, in recovery generation
// generation: the percentages times the generation. Traefik balances by the ratio of the
// weights, so the split is the step's in every generation, and the weights tell the
// generations apart: a router that still serves the object of an older generation, which
// Traefik's runtime configuration does not identify, never shows the weights of the current
// one.
func (p Promotion) Weights(step int, generation int64) map[string]int64 {
	return map[string]int64{p.Confirmed: (100 - p.Steps[step]) * generation, p.Candidate: p.Steps[step] * generation}
}

// Errors of the canary.
var (
	// ErrStaleLeader: the caller's generation is not the record's, or the environment is not
	// open.
	ErrStaleLeader = errors.New("canary: the leader generation is not the current one")
	// ErrNotServed: a router does not serve the step yet; Reconcile verifies again on the next
	// call.
	ErrNotServed = errors.New("canary: the routers do not serve the step yet")
	// ErrRaced: the weighted object changed while the state was read; Reconcile reads again on
	// the next call.
	ErrRaced = errors.New("canary: the weighted object changed while the state was read")
	// ErrIdentityChanged: a Service or a workload of the promotion is not the object it
	// started with, a Service sends traffic elsewhere, or the route changed. The promotion
	// stops; what replaces it is the caller's decision.
	ErrIdentityChanged = errors.New("canary: the objects of the promotion are not the ones it started with")
	// ErrNewerState: the promotion's state holds a field this operator does not know, so a
	// newer operator wrote it. This one neither acts on it nor writes it back.
	ErrNewerState = errors.New("canary: the promotion's state was written by a newer operator")
	// ErrAnalysisFailed: the AnalysisRun of a step did not succeed. The promotion stops for
	// good; what replaces it is the caller's decision.
	ErrAnalysisFailed = errors.New("canary: the analysis of a step did not succeed")
	// ErrHeld: the AnalysisRun of a step ended Inconclusive and the promotion waits for an
	// administrator to continue or abort it. Nothing is compensated.
	ErrHeld = errors.New("canary: the promotion is held")
)

// Routers tells whether every router serves the weights of a TraefikService.
type Routers interface {
	// ServesWeights returns nil when every router serves TraefikService namespace/name with
	// exactly weights, by Service name, through an enabled route of rule on entryPoint that
	// wins over the others of that rule there, and with only ready endpoints behind each
	// Service of nonzero weight.
	ServesWeights(ctx context.Context, namespace, name, rule, entryPoint string, weights map[string]int64) error
}

// Canary drives one promotion. Its state lives in the environment's barrier record, so a new
// process, or a new leader, goes on from the last write that landed. Across replicas the
// guard is the leader election and the conditional writes: every state change is conditional
// on the record's resourceVersion and on the caller's leader generation (a deposed leader's is
// refused), and every write to the weighted object on its UID and resourceVersion. The mutex
// only keeps two reconciles of one Canary in one process from interleaving; it guards nothing
// between processes.
type Canary struct {
	// Writer sends the operator's writes through the barrier; Writer.Generation is the
	// leader generation every state change is conditional on.
	Writer *barrier.Writer
	// Reader reads from the API server, never from a cache.
	Reader    client.Reader
	Routers   Routers
	Promotion Promotion

	// cluster replaces the API server in the tests.
	cluster cluster
	// mu serializes the reconciles of this Canary within the process.
	mu sync.Mutex
}

// cluster is what Reconcile reads and writes.
type cluster interface {
	// weighted reads the weighted object; nil when it is absent.
	weighted(ctx context.Context) (*unstructured.Unstructured, error)
	// state reads the promotion's state; ok is false before Start.
	state(ctx context.Context) (s State, ok bool, err error)
	// change writes the state compute returns from the state read, on condition that the
	// record did not change since the read and that the caller still leads; on a conflict it
	// reads and computes again.
	change(ctx context.Context, compute func(s State, ok bool) (State, error)) error
	// create creates obj and sets its UID and resourceVersion.
	create(ctx context.Context, obj *unstructured.Unstructured) error
	// update writes obj on condition of its UID and resourceVersion.
	update(ctx context.Context, obj *unstructured.Unstructured) error
	// remove deletes obj on condition of its UID and resourceVersion.
	remove(ctx context.Context, obj *unstructured.Unstructured) error
	// serves tells whether every router serves the weights.
	serves(ctx context.Context, weights map[string]int64) error
	// identity reads the promotion's objects as they are now.
	identity(ctx context.Context) (Identity, error)
	// run reads the AnalysisRun name; nil when it is absent.
	run(ctx context.Context, name string) (*unstructured.Unstructured, error)
	// createRun creates the AnalysisRun obj through the barrier and sets its UID and
	// resourceVersion.
	createRun(ctx context.Context, obj *unstructured.Unstructured) error
	// removeRun deletes the AnalysisRun obj on condition of its UID and resourceVersion.
	removeRun(ctx context.Context, obj *unstructured.Unstructured) error
}

func (c *Canary) on() cluster {
	if c.cluster != nil {
		return c.cluster
	}
	return live{c}
}

// key is the key of the barrier record that holds the promotion's state. The record is a
// ConfigMap, whose keys allow letters, digits, '-', '_' and '.' up to 253 characters: a
// namespace and a name are DNS labels or subdomains, so the dots keep the key unique. A key
// that would be too long is the digest of the namespace and the name.
func (c *Canary) key() string {
	k := "canary." + c.Promotion.Namespace + "." + c.Promotion.Name
	if len(k) <= validation.DNS1123SubdomainMaxLength {
		return k
	}
	sum := sha256.Sum256([]byte(c.Promotion.Namespace + "/" + c.Promotion.Name))
	return "canary." + hex.EncodeToString(sum[:])
}

// runName is the name of the promotion's AnalysisRun number n. A name that would be too long
// is built on the digest of the namespace and the name, as the key of the state is.
func (c *Canary) runName(n int64) string {
	suffix := "-analysis-" + strconv.FormatInt(n, 10)
	if name := c.Promotion.Name + suffix; len(name) <= validation.DNS1123SubdomainMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(c.Promotion.Namespace + "/" + c.Promotion.Name))
	return "canary-" + hex.EncodeToString(sum[:]) + suffix
}

// newRun is the promotion's AnalysisRun number n: the promotion's analysis spec, with
// CandidateServiceArg filled, and its labels.
func (c *Canary) newRun(n int64) (*unstructured.Unstructured, error) {
	spec, err := c.Promotion.runSpec()
	if err != nil {
		return nil, err
	}
	r := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	r.SetGroupVersionKind(AnalysisRun)
	r.SetNamespace(c.Promotion.Namespace)
	r.SetName(c.runName(n))
	r.SetLabels(maps.Clone(c.Promotion.Labels))
	return r, nil
}

func (c *Canary) stateOf(extra map[string]string) (State, bool, error) {
	v, ok := extra[c.key()]
	if !ok {
		return State{}, false, nil
	}
	// A field State does not have is one a newer operator wrote: decoding it into State
	// would drop it, and so would every write of the state that follows.
	dec := json.NewDecoder(strings.NewReader(v))
	dec.DisallowUnknownFields()
	var s State
	if err := dec.Decode(&s); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return State{}, false, fmt.Errorf("%w: the state of %s: %w", ErrNewerState, c.key(), err)
		}
		return State{}, false, fmt.Errorf("canary: the state of %s: %w", c.key(), err)
	}
	if dec.More() {
		return State{}, false, fmt.Errorf("canary: the state of %s: data after the state", c.key())
	}
	return s, true, nil
}

// State reads the promotion's state; ok is false before Start.
func (c *Canary) State(ctx context.Context) (State, bool, error) {
	return c.on().state(ctx)
}

// Start records a promotion that has not started yet, with the identity of its objects as
// they are now; a started one is left as it is.
func (c *Canary) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.Promotion.validate(); err != nil {
		return err
	}
	cl := c.on()
	id, err := cl.identity(ctx)
	if err != nil {
		return err
	}
	id.Steps = c.Promotion.stepsKey()
	return cl.change(ctx, func(s State, ok bool) (State, error) {
		if ok {
			return s, nil
		}
		return Started(id, len(c.Promotion.Steps)-1), nil
	})
}

// observe is what obj publishes in generation; obj nil is an absent object.
func (c *Canary) observe(obj *unstructured.Unstructured, generation int64) Observation {
	if obj == nil {
		return Observation{Step: -1}
	}
	return Observation{Present: true, UID: obj.GetUID(), Version: obj.GetResourceVersion(), Step: c.stepOf(obj, generation)}
}

// stepOf is the step a weighted object publishes in generation: its spec is only a weighted
// list of exactly the promotion's two Services, each on its port with only a name, a port and
// a weight, and the weights are a step's in that generation. Otherwise -1.
func (c *Canary) stepOf(obj *unstructured.Unstructured, generation int64) int {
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
	for step := range c.Promotion.Steps {
		if maps.Equal(got, c.Promotion.Weights(step, generation)) {
			return step
		}
	}
	return -1
}

// setWeights sets the weighted services of obj to the weights of step in generation.
func (c *Canary) setWeights(obj *unstructured.Unstructured, step int, generation int64) {
	w := c.Promotion.Weights(step, generation)
	obj.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{
		map[string]any{"name": c.Promotion.Confirmed, "port": c.Promotion.Port, "weight": w[c.Promotion.Confirmed]},
		map[string]any{"name": c.Promotion.Candidate, "port": c.Promotion.Port, "weight": w[c.Promotion.Candidate]},
	}}}
}

// sameVersion tells whether two reads of the weighted object read the same version of it, or
// both found it absent.
func sameVersion(a, b *unstructured.Unstructured) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.GetUID() == b.GetUID() && a.GetResourceVersion() == b.GetResourceVersion()
}

// snapshot reads the weighted object, the state, and the object again. When the two reads of
// the object agree, the object did not change while the state was read, so the state and the
// object are what they both were at the moment the state was read; otherwise ErrRaced. It
// then reads the AnalysisRun the state's analysis names, nil when there is none: a decision
// on the run lands only on the state it was read for, so a run read after the state is safe
// to act on.
func (c *Canary) snapshot(ctx context.Context, cl cluster) (State, *unstructured.Unstructured, *unstructured.Unstructured, error) {
	first, err := cl.weighted(ctx)
	if err != nil {
		return State{}, nil, nil, err
	}
	s, ok, err := cl.state(ctx)
	if err != nil {
		return State{}, nil, nil, err
	}
	if !ok {
		return State{}, nil, nil, errors.New("canary: the promotion has not started")
	}
	obj, err := cl.weighted(ctx)
	if err != nil {
		return State{}, nil, nil, err
	}
	if !sameVersion(first, obj) {
		return State{}, nil, nil, ErrRaced
	}
	var r *unstructured.Unstructured
	if s.Analysis.Run != 0 {
		if r, err = cl.run(ctx, c.runName(s.Analysis.Run)); err != nil {
			return State{}, nil, nil, err
		}
	}
	return s, obj, r, nil
}

// observeRun is what r tells of an AnalysisRun; r nil is an absent run.
func observeRun(r *unstructured.Unstructured) RunObservation {
	if r == nil {
		return RunObservation{}
	}
	phase, _, _ := unstructured.NestedString(r.Object, "status", "phase")
	return RunObservation{Present: true, UID: r.GetUID(), Version: r.GetResourceVersion(), Phase: phase}
}

// checkIdentity fails with ErrIdentityChanged when the promotion's objects are not the ones s
// started with.
func checkIdentity(ctx context.Context, cl cluster, s State) error {
	id, err := cl.identity(ctx)
	if err != nil {
		return err
	}
	// The steps are the promotion's, not the cluster's: Reconcile checks them against the
	// ones Start recorded.
	id.Steps = s.Identity.Steps
	if id != s.Identity {
		return fmt.Errorf("%w: started with %+v, now %+v", ErrIdentityChanged, s.Identity, id)
	}
	return nil
}

// Reconcile reads the state and the weighted object at one moment, takes the next decision
// and carries it out: at most one write to the cluster and the state change that goes with it.
// Every state change lands only on the state the decision was taken on (ErrStateMoved
// otherwise). It returns the decision. A Verify whose routers do not serve the step yet
// returns ErrNotServed and changes nothing.
func (c *Canary) Reconcile(ctx context.Context) (Decision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl := c.on()
	s, obj, r, err := c.snapshot(ctx, cl)
	if err != nil {
		return Decision{}, c.wrap(Decision{}, err)
	}
	// The weights are read and written by the promotion's steps: they must be the ones it
	// started with.
	if got := c.Promotion.stepsKey(); got != s.Identity.Steps || s.Last != len(c.Promotion.Steps)-1 {
		return Decision{}, c.wrap(Decision{}, fmt.Errorf("%w: the promotion started with steps %s, it runs %s", ErrIdentityChanged, s.Identity.Steps, got))
	}
	if err := checkIdentity(ctx, cl, s); err != nil {
		return Decision{}, c.wrap(Decision{}, err)
	}
	o := c.observe(obj, s.Generation)
	o.Run = observeRun(r)
	o.Continue = c.Promotion.Continue
	d := Next(s, o)
	switch d.Kind {
	case Wait, AwaitAnalysis:
		return d, nil
	case Stop:
		err = fmt.Errorf("%w: the AnalysisRun ended %s", ErrAnalysisFailed, s.Failed)
	case Held:
		err = fmt.Errorf("%w: %s at step %d, generation %d, run %d", ErrHeld, s.Held.Reason, s.Held.Step, s.Held.Generation, s.Held.Run)
	case RecordHold:
		if err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.HeldOn(), nil }); err == nil {
			err = fmt.Errorf("%w: %s: AnalysisRun %s of step %d ended %s", ErrHeld, ReasonAnalysisInconclusive, c.runName(s.Analysis.Run), d.Step, o.Run.Phase)
		}
	case Continue:
		err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Continued(), nil })
	case StartAnalysis:
		err = c.startAnalysis(ctx, cl, s)
	case RemoveRun:
		// As for the weighted object: another run is asked for first, on condition of the
		// state the decision was taken on, so a binding of this run that landed meanwhile
		// refuses it, and a binding decided before it is refused once it lands.
		if err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Renewed(), nil }); err == nil {
			err = cl.removeRun(ctx, r)
		}
	case RenewRun:
		err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Renewed(), nil })
	case Certify:
		err = c.certify(ctx, cl, s)
	case RecordFailure:
		if err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.FailedWith(o.Run.Phase), nil }); err == nil {
			err = fmt.Errorf("%w: AnalysisRun %s ended %s", ErrAnalysisFailed, c.runName(s.Analysis.Run), o.Run.Phase)
		}
	case RecordLoss:
		err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Lost(), nil })
	case Create:
		err = c.create(ctx, cl, s)
	case Remove:
		// The removal is recorded first, on condition of the state the decision was taken
		// on: a binding of this object that landed meanwhile refuses it, and a binding
		// decided before it is refused once it lands.
		if s.Removing != obj.GetUID() {
			err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Discarded(obj.GetUID()), nil })
		}
		if err == nil {
			err = cl.remove(ctx, obj)
		}
	case Publish:
		// The weights move only from weights the routers serve now: in the progress, the
		// certified step, whose route may have gone since; in the start and the recovery,
		// step 0 of the object just created, before the frozen step goes out (plan section
		// 6.2). The proof is not a certification: a recovery verifies only the frozen step.
		if err := cl.serves(ctx, c.Promotion.Weights(o.Step, s.Generation)); err != nil {
			return d, c.wrap(d, fmt.Errorf("%w: step %d before publishing step %d: %w", ErrNotServed, o.Step, d.Step, err))
		}
		c.setWeights(obj, d.Step, s.Generation)
		if err = cl.update(ctx, obj); err == nil {
			// The objects of the promotion may change between the check and the write; the
			// promotion stops on the next read, and nothing is certified on them.
			err = checkIdentity(ctx, cl, s)
		}
	case Verify:
		err = c.verify(ctx, cl, s, o, d.Step)
	case Resume:
		err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Resumed(), nil })
	}
	return d, c.wrap(d, err)
}

func (c *Canary) wrap(d Decision, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("canary %s/%s: %s: %w", c.Promotion.Namespace, c.Promotion.Name, d, err)
}

// create records the creation, creates the weighted object of s's generation at step 0, and
// binds it by the UID the API server gave it. A binding that does not land leaves an object no
// state binds, which the next reconcile removes; a recorded creation whose object is gone is a
// loss.
func (c *Canary) create(ctx context.Context, cl cluster, s State) error {
	recorded := s.Creation()
	if err := c.commit(ctx, cl, s, func(cur State) (State, error) { return recorded, nil }); err != nil {
		return err
	}
	fresh := &unstructured.Unstructured{}
	fresh.SetGroupVersionKind(TraefikService)
	fresh.SetNamespace(c.Promotion.Namespace)
	fresh.SetName(c.Promotion.Name)
	fresh.SetLabels(maps.Clone(c.Promotion.Labels))
	c.setWeights(fresh, 0, s.Generation)
	if err := cl.create(ctx, fresh); err != nil {
		return err
	}
	return c.commit(ctx, cl, recorded, func(cur State) (State, error) { return cur.Bound(fresh.GetUID()), nil })
}

// commit writes the change next of a decision taken on state s, on condition that the state
// is still s.
func (c *Canary) commit(ctx context.Context, cl cluster, s State, next func(State) (State, error)) error {
	return cl.change(ctx, func(cur State, _ bool) (State, error) { return commit(s, cur, next) })
}

// verify checks that every router serves step of the bound object, reads the object and the
// identity again, and certifies the step on the evidence, on condition that the state is
// still the one the routers were read for.
func (c *Canary) verify(ctx context.Context, cl cluster, s State, o Observation, step int) error {
	if err := cl.serves(ctx, c.Promotion.Weights(step, s.Generation)); err != nil {
		return fmt.Errorf("%w: %w", ErrNotServed, err)
	}
	e := Evidence{Generation: s.Generation, UID: o.UID, Version: o.Version, Step: step}
	after, err := cl.weighted(ctx)
	if err != nil {
		return err
	}
	if err := checkIdentity(ctx, cl, s); err != nil {
		return err
	}
	if c.Promotion.Analysis == nil || c.Promotion.Steps[step] == 0 {
		return c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Certified(e, c.observe(after, s.Generation)) })
	}
	// The candidate takes traffic in this step: an AnalysisRun judges it before it is
	// certified (ApplyDesign.tla: StartAnalysis after VerifyTraffic).
	return c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Analyzing(e, c.observe(after, s.Generation)) })
}

// startAnalysis creates the run the analysis of s names, through the barrier, and binds it by
// the UID the API server gave it. A binding that does not land leaves a run no state binds,
// which the next reconcile removes.
func (c *Canary) startAnalysis(ctx context.Context, cl cluster, s State) error {
	r, err := c.newRun(s.Analysis.Run)
	if err != nil {
		return err
	}
	if err := cl.createRun(ctx, r); err != nil {
		return err
	}
	return c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.RunBound(r.GetUID()), nil })
}

// certify certifies the step of the analysis of s, whose bound run succeeded, on the object
// read again: a write to the object since the evidence was taken certifies nothing.
func (c *Canary) certify(ctx context.Context, cl cluster, s State) error {
	after, err := cl.weighted(ctx)
	if err != nil {
		return err
	}
	if err := checkIdentity(ctx, cl, s); err != nil {
		return err
	}
	return c.commit(ctx, cl, s, func(cur State) (State, error) {
		return cur.Certified(s.Analysis.Evidence, c.observe(after, s.Generation))
	})
}

// live is the cluster of a Canary: the API server, through the barrier writer.
type live struct{ c *Canary }

func (l live) weighted(ctx context.Context) (*unstructured.Unstructured, error) {
	p := l.c.Promotion
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(TraefikService)
	err := l.c.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: p.Name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("canary: read TraefikService %s/%s: %w", p.Namespace, p.Name, err)
	}
	return obj, nil
}

func (l live) state(ctx context.Context) (State, bool, error) {
	b, err := l.c.Writer.Record.Get(ctx, l.c.Writer.Environment)
	if err != nil {
		return State{}, false, err
	}
	return l.c.stateOf(b.Extra)
}

func (l live) change(ctx context.Context, compute func(State, bool) (State, error)) error {
	w := l.c.Writer
	return w.Record.ChangeExtra(ctx, w.Environment, func(b barrier.Record, extra map[string]string) (bool, error) {
		if b.Generation != w.Generation || b.Phase != barrier.PhaseOpen {
			return false, fmt.Errorf("%w: generation %d on a record of generation %d, %s", ErrStaleLeader, w.Generation, b.Generation, b.Phase)
		}
		s, ok, err := l.c.stateOf(extra)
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
		extra[l.c.key()] = string(v)
		return true, nil
	})
}

func (l live) create(ctx context.Context, obj *unstructured.Unstructured) error {
	_, err := l.c.Writer.Create(ctx, obj)
	return err
}

func (l live) update(ctx context.Context, obj *unstructured.Unstructured) error {
	_, err := l.c.Writer.Update(ctx, obj)
	return err
}

func (l live) remove(ctx context.Context, obj *unstructured.Unstructured) error {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	err := l.c.Writer.Client.Delete(ctx, obj, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (l live) serves(ctx context.Context, weights map[string]int64) error {
	return l.c.Routers.ServesWeights(ctx, l.c.Promotion.Namespace, l.c.Promotion.Name, l.c.Promotion.Rule, l.c.Promotion.EntryPoint, weights)
}

func (l live) run(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(AnalysisRun)
	err := l.c.Reader.Get(ctx, client.ObjectKey{Namespace: l.c.Promotion.Namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("canary: read AnalysisRun %s/%s: %w", l.c.Promotion.Namespace, name, err)
	}
	return obj, nil
}

func (l live) createRun(ctx context.Context, obj *unstructured.Unstructured) error {
	_, err := l.c.Writer.Create(ctx, obj)
	return err
}

func (l live) removeRun(ctx context.Context, obj *unstructured.Unstructured) error {
	return l.remove(ctx, obj)
}

// identity reads the two Services and the two workloads from the API server.
func (l live) identity(ctx context.Context) (Identity, error) {
	p := l.c.Promotion
	id := Identity{Rule: p.Rule + " on " + p.EntryPoint}
	destinations := sha256.New()
	for _, svc := range []struct {
		name string
		uid  *types.UID
	}{{p.Confirmed, &id.ConfirmedService}, {p.Candidate, &id.CandidateService}} {
		s := &corev1.Service{}
		if err := l.c.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: svc.name}, s); err != nil {
			return Identity{}, fmt.Errorf("canary: read Service %s/%s: %w", p.Namespace, svc.name, err)
		}
		*svc.uid = s.UID
		b, err := json.Marshal(struct {
			Selector map[string]string    `json:"selector"`
			Ports    []corev1.ServicePort `json:"ports"`
		}{s.Spec.Selector, s.Spec.Ports})
		if err != nil {
			return Identity{}, err
		}
		destinations.Write(b)
		destinations.Write([]byte{0})
	}
	id.Destinations = hex.EncodeToString(destinations.Sum(nil))
	templates := sha256.New()
	for _, w := range []struct {
		workload Workload
		uid      *types.UID
	}{{p.ConfirmedWorkload, &id.ConfirmedWorkload}, {p.CandidateWorkload, &id.CandidateWorkload}} {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(w.workload.GVK)
		if err := l.c.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: w.workload.Name}, obj); err != nil {
			return Identity{}, fmt.Errorf("canary: read %s %s/%s: %w", w.workload.GVK.Kind, p.Namespace, w.workload.Name, err)
		}
		*w.uid = obj.GetUID()
		// A Deployment's pods come from spec.template; a bare Pod is its own template.
		template, ok, err := unstructured.NestedMap(obj.Object, "spec", "template")
		if err != nil {
			return Identity{}, err
		}
		if !ok {
			template, _, _ = unstructured.NestedMap(obj.Object, "spec")
		}
		b, err := json.Marshal(template)
		if err != nil {
			return Identity{}, err
		}
		templates.Write(b)
		templates.Write([]byte{0})
	}
	id.Templates = hex.EncodeToString(templates.Sum(nil))
	return id, nil
}
