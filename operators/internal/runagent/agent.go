// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package runagent is the cell's agent of workflow runs (formal/runs/WorkflowRun.tla, the
// agent's actions). Each round it applies the API's due commands (generation 1 writes the
// run's WorkflowRun, generation 2 stops it) and acknowledges them, then reports what it sees
// of every run of the cell that still holds capacity, and lets go of what the API already
// holds: a pod's outcome finalizer once its outcome is accepted, the Job's condition
// finalizer once its condition is, the WorkflowRun once the run's reservation is released.
//
// The agent keeps no state between rounds. What it must do next follows from the API's
// open list and from the cluster: a report the API did not take (ahead of its
// acknowledgement, or lost on the way) is made again in the next round, with a new ID and
// no attempt budget (#1361), and a run absent from the open list has released its
// reservation, which is final.
package runagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Gateway is what the agent asks of the cell gateway (cellapi.Client).
type Gateway interface {
	RunsDue(ctx context.Context, batch int32) ([]cellapi.RunCommand, error)
	AcknowledgeRun(ctx context.Context, runID string, ack cellapi.RunAcknowledgement) error
	RunsOpen(ctx context.Context, afterRunID string, batch int32) ([]cellapi.OpenRun, error)
	ReportRun(ctx context.Context, runID string, r cellapi.RunReport) (string, error)
}

// Config is what the agent needs.
type Config struct {
	CellID string
	// PlatformNamespace holds the cell's EnvironmentRegistrations.
	PlatformNamespace string
	Gateway           Gateway
	// Reader reads straight from the API server: an absence the agent reports must be one
	// the API server answered.
	Reader client.Reader
	Writer client.Writer
	// Batch is how many runs one due or open page asks for.
	Batch int32
	// Interval is the pause between two rounds.
	Interval time.Duration
	// Now is the agent's clock; nil is time.Now.
	Now func() time.Time
	Log logr.Logger
}

// Agent is the cell's agent of workflow runs.
type Agent struct{ cfg Config }

// New checks the configuration and returns the agent.
func New(cfg Config) (*Agent, error) {
	switch {
	case cfg.CellID == "" || cfg.PlatformNamespace == "":
		return nil, errors.New("run agent: no cell ID or platform namespace")
	case cfg.Gateway == nil || cfg.Reader == nil || cfg.Writer == nil:
		return nil, errors.New("run agent: no gateway, reader or writer")
	case cfg.Batch < 1 || cfg.Batch > cellapi.MaxRunPods*100:
		return nil, fmt.Errorf("run agent: batch %d", cfg.Batch)
	case cfg.Interval <= 0:
		return nil, fmt.Errorf("run agent: interval %s", cfg.Interval)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Agent{cfg: cfg}, nil
}

// NeedLeaderElection: one agent of a cell reconciles runs at a time, under the delivery
// agent's lease. Two would still be safe (every write is conditional and every report is
// judged by the API), but would report each run twice.
func (a *Agent) NeedLeaderElection() bool { return true }

// Start runs a round every Interval until ctx ends. A failed round is logged; the next one
// starts from what the API and the cluster say then.
func (a *Agent) Start(ctx context.Context) error {
	t := time.NewTicker(a.cfg.Interval)
	defer t.Stop()
	for {
		if err := a.Round(ctx); err != nil && ctx.Err() == nil {
			a.cfg.Log.Error(err, "the round of the workflow runs did not finish")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// ErrRefused is a command the agent does not apply and leaves unacknowledged: a snapshot
// that is not its digest's, no Run namespace for the environment, a WorkflowRun at the run's
// name that is another run's. The API generates commands by construction, so one refused
// here is a bug to raise, not a request to retry; it stays due and is raised every round.
var ErrRefused = errors.New("the agent refuses the run command")

// Round applies the due commands and reports the open runs once. An error of one run does
// not stop the others; the round returns them joined.
func (a *Agent) Round(ctx context.Context) error {
	var errs []error
	due, err := a.cfg.Gateway.RunsDue(ctx, a.cfg.Batch)
	if err != nil {
		errs = append(errs, fmt.Errorf("claim the due runs: %w", err))
	}
	for _, cmd := range due {
		if err := a.apply(ctx, cmd); err != nil {
			errs = append(errs, fmt.Errorf("run %s generation %d: %w", cmd.RunID, cmd.Generation, err))
		}
	}
	after := ""
	for {
		open, err := a.cfg.Gateway.RunsOpen(ctx, after, a.cfg.Batch)
		if err != nil {
			errs = append(errs, fmt.Errorf("list the open runs: %w", err))
			break
		}
		for _, o := range open {
			if err := a.reconcile(ctx, o); err != nil {
				errs = append(errs, fmt.Errorf("run %s: %w", o.RunID, err))
			}
		}
		if int32(len(open)) < a.cfg.Batch {
			break
		}
		after = open[len(open)-1].RunID
	}
	if err := a.release(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// apply writes the command's generation into the cell and acknowledges it, under the UID of
// the WorkflowRun it wrote or stopped.
func (a *Agent) apply(ctx context.Context, cmd cellapi.RunCommand) error {
	switch cmd.Generation {
	case cellapi.RunGenerationCreate:
		wr, err := a.create(ctx, cmd)
		if err != nil {
			return err
		}
		return a.cfg.Gateway.AcknowledgeRun(ctx, cmd.RunID, cellapi.RunAcknowledgement{Generation: cmd.Generation, WorkflowRunUID: string(wr.UID)})
	case cellapi.RunGenerationStop:
		uid, err := a.stop(ctx, cmd)
		if err != nil {
			return err
		}
		return a.cfg.Gateway.AcknowledgeRun(ctx, cmd.RunID, cellapi.RunAcknowledgement{Generation: cmd.Generation, WorkflowRunUID: uid})
	default:
		return fmt.Errorf("%w: generation %d", ErrRefused, cmd.Generation)
	}
}

// runNamespace is the Run namespace the cell's registration authorizes for the
// environment, with the environment's identity.
func (a *Agent) runNamespace(ctx context.Context, tenantID, environmentUID string) (string, loopruntimev1.EnvironmentIdentity, error) {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := a.cfg.Reader.List(ctx, &regs, client.InNamespace(a.cfg.PlatformNamespace)); err != nil {
		return "", loopruntimev1.EnvironmentIdentity{}, fmt.Errorf("list the registrations: %w", err)
	}
	for _, reg := range regs.Items {
		id := reg.Spec.Identity
		if reg.Spec.CellID != a.cfg.CellID || id.EnvironmentUID != environmentUID || id.TenantID != tenantID {
			continue
		}
		for _, ns := range reg.Spec.Namespaces {
			if ns.Role == loopruntimev1.NamespaceRoleRun {
				return ns.Name, id, nil
			}
		}
	}
	return "", loopruntimev1.EnvironmentIdentity{}, fmt.Errorf("%w: the cell registers no Run namespace for environment %s of tenant %s", ErrRefused, environmentUID, tenantID)
}

// create writes the run's WorkflowRun, or finds the one an earlier attempt wrote.
func (a *Agent) create(ctx context.Context, cmd cellapi.RunCommand) (*loopruntimev1.WorkflowRun, error) {
	sum := sha256.Sum256(cmd.Snapshot)
	if hex.EncodeToString(sum[:]) != cmd.SnapshotDigest {
		return nil, fmt.Errorf("%w: the snapshot does not match its digest %s", ErrRefused, cmd.SnapshotDigest)
	}
	ns, identity, err := a.runNamespace(ctx, cmd.TenantID, cmd.EnvironmentUID)
	if err != nil {
		return nil, err
	}
	want := &loopruntimev1.WorkflowRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: loopruntimev1.RunObjectName(cmd.RunID),
			Labels:     map[string]string{loopruntimev1.LabelRunID: cmd.RunID},
			Finalizers: []string{loopruntimev1.RunFinalizer},
		},
		Spec: loopruntimev1.WorkflowRunSpec{
			RunID: cmd.RunID, WorkflowID: cmd.WorkflowID, Stage: int32(cmd.Stage), Attempt: int32(cmd.Attempt),
			Identity: identity, Component: cmd.Component, ActiveDeadlineSeconds: int64(cmd.ActiveDeadlineSeconds),
			Snapshot: cmd.Snapshot, SnapshotDigest: cmd.SnapshotDigest,
		},
	}
	if in := cmd.Input; in != nil {
		want.Spec.Input = &loopruntimev1.WorkflowRunInput{ObjectKey: in.ObjectKey, ObjectVersion: in.ObjectVersion, Digest: in.Digest}
	}
	err = a.cfg.Writer.Create(ctx, want)
	if err == nil {
		return want, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("write the WorkflowRun: %w", err)
	}
	got := &loopruntimev1.WorkflowRun{}
	if err := a.cfg.Reader.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
		return nil, fmt.Errorf("read the WorkflowRun at the run's name: %w", err)
	}
	if got.Spec.RunID != cmd.RunID || got.Spec.SnapshotDigest != cmd.SnapshotDigest {
		return nil, fmt.Errorf("%w: the WorkflowRun at the run's name is of run %s, snapshot %s", ErrRefused, got.Spec.RunID, got.Spec.SnapshotDigest)
	}
	return got, nil
}

// stop sets the stop of the run's WorkflowRun, under the UID it read, and returns that UID.
// A run whose WorkflowRun is gone has nothing left to stop in the cell: its Job, controlled
// by the WorkflowRun, goes with it, and the reports say what is left.
func (a *Agent) stop(ctx context.Context, cmd cellapi.RunCommand) (string, error) {
	wr, err := a.find(ctx, cmd.RunID)
	if err != nil || wr == nil {
		return "", err
	}
	if wr.Spec.Stop {
		return string(wr.UID), nil
	}
	next := wr.DeepCopy()
	next.Spec.Stop = true
	if err := a.cfg.Writer.Patch(ctx, next, client.MergeFromWithOptions(wr, client.MergeFromWithOptimisticLock{})); err != nil {
		return "", fmt.Errorf("stop WorkflowRun %s: %w", wr.UID, err)
	}
	return string(wr.UID), nil
}

// find is the run's WorkflowRun, by its label across the cell's namespaces; nil when there
// is none. Two are an integrity error: only the agent writes them, one per run.
func (a *Agent) find(ctx context.Context, runID string) (*loopruntimev1.WorkflowRun, error) {
	var list loopruntimev1.WorkflowRunList
	if err := a.cfg.Reader.List(ctx, &list, client.MatchingLabels{loopruntimev1.LabelRunID: runID}); err != nil {
		return nil, fmt.Errorf("find the WorkflowRun: %w", err)
	}
	var found []loopruntimev1.WorkflowRun
	for _, wr := range list.Items {
		if wr.Spec.RunID == runID && wr.Name == loopruntimev1.RunObjectName(runID) {
			found = append(found, wr)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	return nil, fmt.Errorf("%w: %d WorkflowRuns of the run", ErrRefused, len(found))
}

// observation is what the agent reads of a run, in the order the report needs: the
// WorkflowRun first, the Job at the run's name and the pods after.
type observation struct {
	wr   *loopruntimev1.WorkflowRun
	job  *batchv1.Job
	pods []corev1.Pod
}

func (a *Agent) observe(ctx context.Context, runID string) (observation, error) {
	wr, err := a.find(ctx, runID)
	if err != nil || wr == nil {
		return observation{}, err
	}
	o := observation{wr: wr}
	job := &batchv1.Job{}
	err = a.cfg.Reader.Get(ctx, types.NamespacedName{Namespace: wr.Namespace, Name: loopruntimev1.RunObjectName(runID)}, job)
	switch {
	case err == nil:
		o.job = job
	case !apierrors.IsNotFound(err):
		return observation{}, fmt.Errorf("read the run's Job: %w", err)
	}
	var pods corev1.PodList
	if err := a.cfg.Reader.List(ctx, &pods, client.InNamespace(wr.Namespace), client.MatchingLabels{loopruntimev1.LabelRunID: runID}); err != nil {
		return observation{}, fmt.Errorf("list the run's pods: %w", err)
	}
	o.pods = pods.Items
	return o, nil
}

// reconcile reports what the cell sees of an open run, and lets go of what the API holds.
func (a *Agent) reconcile(ctx context.Context, open cellapi.OpenRun) error {
	if open.AckedGeneration < cellapi.RunGenerationCreate {
		// Nothing applied yet: the due loop acknowledges first.
		return nil
	}
	o, err := a.observe(ctx, open.RunID)
	if err != nil {
		return err
	}
	report, err := a.report(ctx, open, o)
	if err != nil {
		return err
	}
	outcome, err := a.cfg.Gateway.ReportRun(ctx, open.RunID, report)
	if err != nil {
		return fmt.Errorf("report: %w", err)
	}
	if outcome != cellapi.OutcomeAccepted {
		// Ahead of the API's acknowledgement, or older than its facts: the next round reports
		// again what it sees then.
		return nil
	}
	return a.letGo(ctx, report, o)
}

// report builds the run's report from the observation. A loss of the condition is reported
// only after the WorkflowRun's status was read again and still holds none
// (LossRereadsStatus).
func (a *Agent) report(ctx context.Context, open cellapi.OpenRun, o observation) (cellapi.RunReport, error) {
	r := cellapi.RunReport{
		Generation: open.AckedGeneration, ReportID: uuid.NewString(), JobCondition: cellapi.JobConditionNone, Pods: []cellapi.RunPod{},
	}
	if slot := open.DeadlineSlotMillis; slot > 0 {
		r.StampSlot = a.cfg.Now().UnixMilli() / slot
	}
	if o.wr != nil {
		r.WorkflowRunUID, r.PersistedJobUID = string(o.wr.UID), o.wr.Status.JobUID
		if c := o.wr.Status.JobCondition; c != nil {
			r.JobCondition, r.ConditionOf = conditionOf(c.Type), c.JobUID
		}
	}
	if o.job != nil {
		r.JobAtName = string(o.job.UID)
	}
	bound := open.BoundJobUID
	if r.JobCondition == cellapi.JobConditionNone && bound != "" && (o.job == nil || string(o.job.UID) != bound) {
		lost, err := a.conditionLost(ctx, open.RunID, bound)
		if err != nil {
			return cellapi.RunReport{}, err
		}
		r.ConditionLost = lost
	}
	for i := range o.pods {
		if len(r.Pods) == cellapi.MaxRunPods {
			break
		}
		outcome, err := a.podOutcome(ctx, &o.pods[i])
		if err != nil {
			return cellapi.RunReport{}, err
		}
		if outcome == "" {
			continue
		}
		jobUID := ""
		if ref := metav1.GetControllerOf(&o.pods[i]); ref != nil && ref.Kind == "Job" {
			jobUID = string(ref.UID)
		}
		r.Pods = append(r.Pods, cellapi.RunPod{UID: string(o.pods[i].UID), JobUID: jobUID, Outcome: outcome})
	}
	return r, nil
}

func conditionOf(t loopruntimev1.JobTerminalCondition) string {
	if t == loopruntimev1.JobTerminalComplete {
		return cellapi.JobConditionComplete
	}
	return cellapi.JobConditionFailed
}

// conditionLost reads the WorkflowRun again: the bound Job is gone, and only a status that
// still holds no condition of it makes the condition lost.
func (a *Agent) conditionLost(ctx context.Context, runID, bound string) (bool, error) {
	wr, err := a.find(ctx, runID)
	if err != nil {
		return false, err
	}
	return wr == nil || wr.Status.JobCondition == nil || wr.Status.JobCondition.JobUID != bound, nil
}

// podOutcome is the pod's final phase, lost for a pod whose node is gone before its kubelet
// reported one, and "" for a pod still running.
func (a *Agent) podOutcome(ctx context.Context, pod *corev1.Pod) (string, error) {
	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		return cellapi.PodOutcomeSucceeded, nil
	case corev1.PodFailed:
		return cellapi.PodOutcomeFailed, nil
	}
	if pod.Spec.NodeName == "" {
		return "", nil
	}
	err := a.cfg.Reader.Get(ctx, types.NamespacedName{Name: pod.Spec.NodeName}, &corev1.Node{})
	switch {
	case apierrors.IsNotFound(err):
		return cellapi.PodOutcomeLost, nil
	case err != nil:
		return "", fmt.Errorf("read node %s of pod %s: %w", pod.Spec.NodeName, pod.UID, err)
	}
	return "", nil
}

// letGo removes the finalizers the accepted report made unnecessary: a pod's once its outcome
// is in the API, the Job's condition finalizer once the Job is going and its condition is in
// the API or it never reached one, with no pod left.
func (a *Agent) letGo(ctx context.Context, r cellapi.RunReport, o observation) error {
	reported := map[string]bool{}
	for _, p := range r.Pods {
		reported[p.UID] = true
	}
	for i := range o.pods {
		pod := &o.pods[i]
		// A pod deleted before it was scheduled never ran the wrapper, so it was never
		// admitted and has no outcome the API waits for.
		unscheduled := pod.DeletionTimestamp != nil && pod.Spec.NodeName == ""
		if (reported[string(pod.UID)] || unscheduled) && slices.Contains(pod.Finalizers, loopruntimev1.RunPodFinalizer) {
			if err := a.dropFinalizer(ctx, pod, loopruntimev1.RunPodFinalizer); err != nil {
				return err
			}
		}
	}
	job := o.job
	if job == nil || job.DeletionTimestamp == nil || len(o.pods) > 0 || !slices.Contains(job.Finalizers, loopruntimev1.RunJobFinalizer) {
		return nil
	}
	if terminal(job) && !(r.JobCondition != cellapi.JobConditionNone && r.ConditionOf == string(job.UID)) {
		return nil
	}
	return a.dropFinalizer(ctx, job, loopruntimev1.RunJobFinalizer)
}

func terminal(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

// dropFinalizer removes one finalizer, under the object's UID and resourceVersion.
func (a *Agent) dropFinalizer(ctx context.Context, obj client.Object, finalizer string) error {
	base := obj.DeepCopyObject().(client.Object)
	obj.SetFinalizers(slices.DeleteFunc(slices.Clone(obj.GetFinalizers()), func(f string) bool { return f == finalizer }))
	err := a.cfg.Writer.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove %s from %s: %w", finalizer, obj.GetUID(), err)
	}
	return nil
}

// release lets go of every WorkflowRun whose run left the open list: its reservation is
// released, which is final, so the API holds every fact of it. The WorkflowRun is deleted
// in the foreground, so its Job goes before it.
func (a *Agent) release(ctx context.Context) error {
	var list loopruntimev1.WorkflowRunList
	if err := a.cfg.Reader.List(ctx, &list, client.HasLabels{loopruntimev1.LabelRunID}); err != nil {
		return fmt.Errorf("list the WorkflowRuns: %w", err)
	}
	var errs []error
	for i := range list.Items {
		wr := &list.Items[i]
		open, err := a.isOpen(ctx, wr.Spec.RunID)
		if err != nil || open {
			errs = append(errs, err)
			continue
		}
		// The API holds every fact of the run: what still holds its Job and pods goes.
		if err := a.collect(ctx, wr); err != nil {
			errs = append(errs, err)
			continue
		}
		if wr.DeletionTimestamp == nil {
			err := a.cfg.Writer.Delete(ctx, wr, client.Preconditions{UID: ptr.To(wr.UID)}, client.PropagationPolicy(metav1.DeletePropagationForeground))
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				errs = append(errs, fmt.Errorf("delete WorkflowRun %s: %w", wr.UID, err))
			}
			continue
		}
		if slices.Contains(wr.Finalizers, loopruntimev1.RunFinalizer) && !slices.Contains(wr.Finalizers, metav1.FinalizerDeleteDependents) {
			errs = append(errs, a.dropFinalizer(ctx, wr, loopruntimev1.RunFinalizer))
		}
	}
	return errors.Join(errs...)
}

// collect removes the run's finalizers from its pods and from the Job the WorkflowRun
// controls, once the run's reservation is released.
func (a *Agent) collect(ctx context.Context, wr *loopruntimev1.WorkflowRun) error {
	o, err := a.observe(ctx, wr.Spec.RunID)
	if err != nil {
		return err
	}
	for i := range o.pods {
		if slices.Contains(o.pods[i].Finalizers, loopruntimev1.RunPodFinalizer) {
			if err := a.dropFinalizer(ctx, &o.pods[i], loopruntimev1.RunPodFinalizer); err != nil {
				return err
			}
		}
	}
	if job := o.job; job != nil && slices.Contains(job.Finalizers, loopruntimev1.RunJobFinalizer) {
		if owner := metav1.GetControllerOf(job); owner != nil && owner.UID == wr.UID {
			return a.dropFinalizer(ctx, job, loopruntimev1.RunJobFinalizer)
		}
	}
	return nil
}

// isOpen asks the API whether the run still holds its reservation: the open list from just
// before the run's ID.
func (a *Agent) isOpen(ctx context.Context, runID string) (bool, error) {
	id, err := uuid.Parse(runID)
	if err != nil {
		return false, fmt.Errorf("%w: run ID %q", ErrRefused, runID)
	}
	before := previousUUID(id)
	open, err := a.cfg.Gateway.RunsOpen(ctx, before, 1)
	if err != nil {
		return false, fmt.Errorf("ask whether run %s is open: %w", runID, err)
	}
	return len(open) == 1 && open[0].RunID == runID, nil
}

// previousUUID is the UUID just before id in byte order, the order the open list pages in.
func previousUUID(id uuid.UUID) string {
	for i := len(id) - 1; i >= 0; i-- {
		if id[i] > 0 {
			id[i]--
			return id.String()
		}
		id[i] = 0xff
	}
	return uuid.Nil.String()
}
