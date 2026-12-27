// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package workflowrun

import (
	"context"
	"errors"
	"fmt"
	"net"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// FieldOwner is the field manager of the operator's writes of runs.
const FieldOwner = "loop-runtime-workflow-run"

// Reconciler owns the Job of each WorkflowRun (WorkflowRun.tla, the operator's actions):
//
//   - Create: a WorkflowRun not stopped, with no Job at its name and none persisted, gets
//     its Job, suspended. A create whose answer was lost is found again at the name.
//   - Adopt (AdoptOnce): the Job at the name that the WorkflowRun controls and that was
//     rendered from its snapshot is persisted in the status, once. Any other Job at the name
//     is never adopted, released or deleted.
//   - Release: only the persisted Job is let run, and only while the run is not stopped.
//   - Persist the condition (M16): the persisted Job's terminal condition is copied to the
//     status before anything deletes the Job.
//   - Stop: the persisted Job, or one the WorkflowRun controls, is deleted in the foreground
//     with a precondition on its UID; the condition finalizer keeps it readable until the
//     API holds its condition (StopKeepsCond, CollectKeepsCond).
//   - A persisted Job that went is never created again: the run's evidence is the API's to
//     judge (JobLost).
//
// The decisive reads go to the API server, never to the cache: a Job that a stale cache
// does not show yet would be created again under a new UID.
type Reconciler struct {
	// Client writes, and reads the WorkflowRun that triggered the reconcile.
	Client client.Client
	// Reader reads straight from the API server.
	Reader client.Reader
	Config RenderConfig
	// Policy checks the network policies of the run's namespace before its Job runs: a run
	// is released only into a namespace whose policies are exactly the platform's.
	Policy PolicyVerifier
}

// PolicyVerifier checks the effective network policies of a Run namespace
// (operators/internal/runpolicy). Any error, a drift or a failed read, keeps the Job
// suspended, and the reconcile is retried with backoff.
type PolicyVerifier interface {
	Verify(ctx context.Context, namespace string) error
}

// SetupWithManager reconciles each WorkflowRun and the Jobs it controls.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.Config.Validate(); err != nil {
		return err
	}
	if r.Policy == nil {
		return errors.New("workflow runs: no network policy verifier")
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("workflow-run").
		For(&loopruntimev1.WorkflowRun{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}

// ErrForeignJob is a Job at the run's name that the WorkflowRun did not create from its
// snapshot, or not the one it persisted. The operator leaves it alone.
var ErrForeignJob = errors.New("the Job at the run's name is not the WorkflowRun's")

// Reconcile takes one step of the run's Job and returns; each write ends the step, and the
// next one reads again.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	wr := &loopruntimev1.WorkflowRun{}
	if err := r.Reader.Get(ctx, req.NamespacedName, wr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	job, err := r.jobAtName(ctx, wr)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The condition first: whatever the step, nothing deletes the persisted Job before its
	// terminal condition is in the status.
	if done, err := r.persistCondition(ctx, wr, job); done || err != nil {
		return ctrl.Result{}, err
	}
	if wr.Spec.Stop {
		return ctrl.Result{}, r.stop(ctx, wr, job)
	}
	// A WorkflowRun being deleted, from outside or at its end, takes no new step: the agent
	// reports it gone, the API holds the run, and its stop comes as any other.
	if wr.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	switch {
	case job == nil && wr.Status.JobUID != "":
		// JobLost: the persisted Job went. It is never created again for the run.
		logger.Info("the run's Job is gone and is not created again", "run", wr.Spec.RunID, "job", wr.Status.JobUID)
		return ctrl.Result{}, nil
	case job == nil:
		return ctrl.Result{}, r.create(ctx, wr)
	case !r.controls(wr, job):
		logger.Error(ErrForeignJob, "left alone", "run", wr.Spec.RunID, "job", job.UID)
		return ctrl.Result{}, nil
	case wr.Status.JobUID == "":
		return ctrl.Result{}, r.adopt(ctx, wr, job)
	case wr.Status.JobUID != string(job.UID):
		logger.Error(ErrForeignJob, "not the persisted Job; left alone", "run", wr.Spec.RunID, "job", job.UID, "persisted", wr.Status.JobUID)
		return ctrl.Result{}, nil
	case !wr.Status.Released:
		return ctrl.Result{}, r.release(ctx, wr, job)
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) jobAtName(ctx context.Context, wr *loopruntimev1.WorkflowRun) (*batchv1.Job, error) {
	job := &batchv1.Job{}
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: wr.Namespace, Name: loopruntimev1.RunObjectName(wr.Spec.RunID)}, job)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the Job of run %s: %w", wr.Spec.RunID, err)
	}
	return job, nil
}

// controls is true for a Job the WorkflowRun is the controller of, rendered from its
// snapshot.
func (r *Reconciler) controls(wr *loopruntimev1.WorkflowRun, job *batchv1.Job) bool {
	owner := metav1.GetControllerOf(job)
	return owner != nil && owner.UID == wr.UID && owner.Kind == "WorkflowRun" &&
		job.Annotations[loopruntimev1.AnnotationRunSnapshotDigest] == wr.Spec.SnapshotDigest
}

// TerminalCondition is the Job's Complete or Failed condition, or "".
func TerminalCondition(job *batchv1.Job) loopruntimev1.JobTerminalCondition {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return loopruntimev1.JobTerminalComplete
		case batchv1.JobFailed:
			return loopruntimev1.JobTerminalFailed
		}
	}
	return ""
}

// persistCondition copies the persisted Job's terminal condition to the status. It returns
// true when it wrote.
func (r *Reconciler) persistCondition(ctx context.Context, wr *loopruntimev1.WorkflowRun, job *batchv1.Job) (bool, error) {
	if wr.Status.JobCondition != nil || job == nil || wr.Status.JobUID == "" || string(job.UID) != wr.Status.JobUID {
		return false, nil
	}
	cond := TerminalCondition(job)
	if cond == "" {
		return false, nil
	}
	next := wr.DeepCopy()
	next.Status.JobCondition = &loopruntimev1.WorkflowRunJobCondition{Type: cond, JobUID: string(job.UID)}
	if err := r.Client.Status().Patch(ctx, next, client.MergeFromWithOptions(wr, client.MergeFromWithOptimisticLock{}), client.FieldOwner(FieldOwner)); err != nil {
		return false, fmt.Errorf("copy the %s condition of Job %s to run %s: %w", cond, job.UID, wr.Spec.RunID, err)
	}
	return true, nil
}

// create renders the run's Job from its snapshot and creates it suspended. A Job that a
// create whose answer was lost left at the name is found by the next read.
func (r *Reconciler) create(ctx context.Context, wr *loopruntimev1.WorkflowRun) error {
	snap, err := ParseSnapshot(wr)
	if err != nil {
		log.FromContext(ctx).Error(err, "the run's Job is not created", "run", wr.Spec.RunID)
		return nil
	}
	param := &loopruntimev1.CellEnvironment{}
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: wr.Namespace, Name: loopruntimev1.CellEnvironmentParameterName}, param); err != nil {
		return fmt.Errorf("read the parameter of run %s's namespace: %w", wr.Spec.RunID, err)
	}
	profile, err := ProfileOf(wr, snap, param)
	if err != nil {
		log.FromContext(ctx).Error(err, "the run's Job is not created", "run", wr.Spec.RunID)
		return nil
	}
	gate := &corev1.Service{}
	if err := r.Reader.Get(ctx, r.Config.GateService, gate); err != nil {
		return fmt.Errorf("read the run gate's Service %v: %w", r.Config.GateService, err)
	}
	if net.ParseIP(gate.Spec.ClusterIP) == nil {
		return fmt.Errorf("the run gate's Service %v has no ClusterIP (%q)", r.Config.GateService, gate.Spec.ClusterIP)
	}
	err = r.Client.Create(ctx, RenderJob(wr, snap, profile, r.Config, gate.Spec.ClusterIP), client.FieldOwner(FieldOwner))
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create the Job of run %s: %w", wr.Spec.RunID, err)
	}
	return nil
}

// adopt persists the Job's UID in the status, conditional on the WorkflowRun read: two
// steps that each read another Job cannot both persist one.
func (r *Reconciler) adopt(ctx context.Context, wr *loopruntimev1.WorkflowRun, job *batchv1.Job) error {
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		// A Job the operator controls is created suspended: one running before it was
		// persisted was not let run by the operator.
		log.FromContext(ctx).Error(ErrForeignJob, "an unsuspended Job is never adopted", "run", wr.Spec.RunID, "job", job.UID)
		return nil
	}
	next := wr.DeepCopy()
	next.Status.JobUID = string(job.UID)
	if err := r.Client.Status().Patch(ctx, next, client.MergeFromWithOptions(wr, client.MergeFromWithOptimisticLock{}), client.FieldOwner(FieldOwner)); err != nil {
		return fmt.Errorf("persist Job %s of run %s: %w", job.UID, wr.Spec.RunID, err)
	}
	return nil
}

// release lets the persisted Job run, conditional on the Job read: a Job replaced at the
// name since is not the one released. The status records it after.
func (r *Reconciler) release(ctx context.Context, wr *loopruntimev1.WorkflowRun, job *batchv1.Job) error {
	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		if err := r.Policy.Verify(ctx, wr.Namespace); err != nil {
			return fmt.Errorf("run %s's Job stays suspended: %w", wr.Spec.RunID, err)
		}
		next := job.DeepCopy()
		next.Spec.Suspend = ptr.To(false)
		if err := r.Client.Patch(ctx, next, client.MergeFromWithOptions(job, client.MergeFromWithOptimisticLock{}), client.FieldOwner(FieldOwner)); err != nil {
			return fmt.Errorf("release Job %s of run %s: %w", job.UID, wr.Spec.RunID, err)
		}
	}
	next := wr.DeepCopy()
	next.Status.Released = true
	if err := r.Client.Status().Patch(ctx, next, client.MergeFromWithOptions(wr, client.MergeFromWithOptimisticLock{}), client.FieldOwner(FieldOwner)); err != nil {
		return fmt.Errorf("record the release of run %s: %w", wr.Spec.RunID, err)
	}
	return nil
}

// stop deletes the Job at the run's name when it is the persisted one or one the
// WorkflowRun controls, in the foreground and only under its UID. A foreign Job at the name
// is never deleted. The deletion leaves the Job readable while its condition finalizer holds
// it.
func (r *Reconciler) stop(ctx context.Context, wr *loopruntimev1.WorkflowRun, job *batchv1.Job) error {
	if job == nil || job.DeletionTimestamp != nil {
		return nil
	}
	if string(job.UID) != wr.Status.JobUID && !r.controls(wr, job) {
		log.FromContext(ctx).Error(ErrForeignJob, "not deleted by the stop", "run", wr.Spec.RunID, "job", job.UID)
		return nil
	}
	err := r.Client.Delete(ctx, job, client.Preconditions{UID: ptr.To(job.UID)}, client.PropagationPolicy(metav1.DeletePropagationForeground))
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete Job %s of run %s: %w", job.UID, wr.Spec.RunID, err)
	}
	return nil
}
