// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/reconcileloop"
)

// A DatabaseRestore runs as a Job of `loop-runtime-ops restore database` in the namespace
// of the customer database clusters, under the cluster's own restore service account,
// which alone may create the temporary cluster and exec into the database pods. The Job
// writes its result as its termination message; the controller copies it into the
// status. A cluster recovers one temporary copy at a time, so restores of the same
// cluster wait for each other, oldest first.

const (
	// LabelDatabaseRestore names the DatabaseRestore a Job runs.
	LabelDatabaseRestore = "runtime.getloopscale.com/database-restore"
	// LabelDatabaseRestoreCluster names the cluster a restore Job works on.
	LabelDatabaseRestoreCluster = "runtime.getloopscale.com/database-restore-cluster"

	databaseRestoreQueuedRequeue = 30 * time.Second
	// databaseRestoreJobTTL keeps a finished Job, and its pod's logs, for a day.
	databaseRestoreJobTTL = int32(24 * 60 * 60)
)

// DatabaseRestoreConfig is what the operator needs to run restores. An empty Image turns
// the controller off: an environment without customer databases runs none.
type DatabaseRestoreConfig struct {
	// Namespace of the customer database clusters; DatabaseRestores live there.
	Namespace string
	// Image of loop-runtime-ops.
	Image string
	// Timeout bounds the recovery of one restore.
	Timeout time.Duration
}

// DatabaseRestoreServiceAccount is the service account a cluster's restore Jobs run as;
// the cluster's chart (infra/helm/platform-postgres) creates it with its Role.
func DatabaseRestoreServiceAccount(cluster string) string { return cluster + "-database-restore" }

// DatabaseRestoreJobName is the Job of a DatabaseRestore.
func DatabaseRestoreJobName(restore string) string {
	name := "dbrestore-" + restore
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

// DatabaseRestoreReconciler runs DatabaseRestores.
//
// +kubebuilder:rbac:groups=runtime.getloopscale.com,namespace=loop-runtime-tenant-databases,resources=databaserestores,verbs=get;list;watch
// +kubebuilder:rbac:groups=runtime.getloopscale.com,namespace=loop-runtime-tenant-databases,resources=databaserestores/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,namespace=loop-runtime-tenant-databases,resources=jobs,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",namespace=loop-runtime-tenant-databases,resources=pods,verbs=get;list
type DatabaseRestoreReconciler struct {
	client.Client
	// Reader reads without the cache: whether another restore of the cluster is running
	// has to be decided on what the API server holds now, and pods are not cached.
	Reader client.Reader
	Config DatabaseRestoreConfig
	Now    func() time.Time
}

// Reconcile moves one DatabaseRestore forward.
func (r *DatabaseRestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	var dr loopruntimev1.DatabaseRestore
	if err := r.Get(ctx, req.NamespacedName, &dr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if dr.Status.IsFinished() {
		return ctrl.Result{}, nil
	}
	base := dr.DeepCopy()

	var job batchv1.Job
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: dr.Namespace, Name: DatabaseRestoreJobName(dr.Name)}, &job)
	switch {
	case apierrors.IsNotFound(err):
		return r.start(ctx, &dr, base)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("get the Job of %s: %w", dr.Name, err)
	}

	finished, failed := jobFinished(&job)
	if !finished {
		if dr.Status.Phase != loopruntimev1.DatabaseRestoreRunning {
			dr.Status.Phase = loopruntimev1.DatabaseRestoreRunning
			dr.Status.JobName = job.Name
			dr.Status.Message = "restoring"
			return ctrl.Result{}, r.patchStatus(ctx, &dr, base)
		}
		return ctrl.Result{}, nil
	}
	result, err := r.jobResult(ctx, &job)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.finish(&dr, result, failed, jobFailureMessage(&job))
	logger.Info("database restore finished", "database", dr.Spec.Database, "phase", dr.Status.Phase, "reason", dr.Status.Reason)
	return ctrl.Result{}, r.patchStatus(ctx, &dr, base)
}

// patchStatus is the single status writer of this controller: a merge patch off the object as
// it was read, so a write never carries a stale copy of fields it did not set.
func (r *DatabaseRestoreReconciler) patchStatus(ctx context.Context, dr, base *loopruntimev1.DatabaseRestore) error {
	return r.Status().Patch(ctx, dr, client.MergeFrom(base))
}

func (r *DatabaseRestoreReconciler) start(ctx context.Context, dr, base *loopruntimev1.DatabaseRestore) (ctrl.Result, error) {
	now := r.now()
	if !dr.Spec.TargetTime.Time.Before(now) {
		dr.Status.Phase = loopruntimev1.DatabaseRestoreFailed
		dr.Status.Reason = loopruntimev1.DatabaseRestoreReasonOutsideWindow
		dr.Status.Message = fmt.Sprintf("the target time %s is not in the past", dr.Spec.TargetTime.UTC().Format(time.RFC3339))
		dr.Status.CompletedAt = &metav1.Time{Time: now}
		return ctrl.Result{}, r.patchStatus(ctx, dr, base)
	}
	ahead, err := r.ahead(ctx, dr)
	if err != nil {
		return ctrl.Result{}, err
	}
	if ahead != "" {
		msg := fmt.Sprintf("waiting for %s on cluster %s", ahead, dr.Spec.Cluster)
		if dr.Status.Phase != loopruntimev1.DatabaseRestorePending || dr.Status.Message != msg {
			dr.Status.Phase = loopruntimev1.DatabaseRestorePending
			dr.Status.Message = msg
			if err := r.patchStatus(ctx, dr, base); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: databaseRestoreQueuedRequeue}, nil
	}

	job := databaseRestoreJob(dr, r.Config)
	if err := controllerutil.SetControllerReference(dr, job, r.Scheme()); err != nil {
		return ctrl.Result{}, fmt.Errorf("own the Job of %s: %w", dr.Name, err)
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("create the Job of %s: %w", dr.Name, err)
	}
	dr.Status.Phase = loopruntimev1.DatabaseRestoreRunning
	dr.Status.JobName = job.Name
	dr.Status.StartedAt = &metav1.Time{Time: now}
	dr.Status.Message = "restoring"
	return ctrl.Result{}, r.patchStatus(ctx, dr, base)
}

// ahead names the restore that keeps dr waiting: a running Job on the same cluster, or an
// older restore of it that has not finished. Empty when dr may start.
func (r *DatabaseRestoreReconciler) ahead(ctx context.Context, dr *loopruntimev1.DatabaseRestore) (string, error) {
	var jobs batchv1.JobList
	if err := r.Reader.List(ctx, &jobs, client.InNamespace(dr.Namespace),
		client.MatchingLabels{LabelDatabaseRestoreCluster: dr.Spec.Cluster}); err != nil {
		return "", fmt.Errorf("list the restore Jobs of %s: %w", dr.Spec.Cluster, err)
	}
	for i := range jobs.Items {
		if done, _ := jobFinished(&jobs.Items[i]); !done {
			return jobs.Items[i].Labels[LabelDatabaseRestore], nil
		}
	}
	var restores loopruntimev1.DatabaseRestoreList
	if err := r.Reader.List(ctx, &restores, client.InNamespace(dr.Namespace)); err != nil {
		return "", fmt.Errorf("list the restores of %s: %w", dr.Spec.Cluster, err)
	}
	waiting := slices.DeleteFunc(restores.Items, func(o loopruntimev1.DatabaseRestore) bool {
		return o.Spec.Cluster != dr.Spec.Cluster || o.Status.IsFinished()
	})
	slices.SortFunc(waiting, func(a, b loopruntimev1.DatabaseRestore) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(waiting) > 0 && waiting[0].Name != dr.Name {
		return waiting[0].Name, nil
	}
	return "", nil
}

// restoreResult is what `loop-runtime-ops restore database` writes as its termination
// message (cmd/loop-runtime-ops/restore_subcmd.go).
type restoreResult struct {
	Reason string `json:"reason"`
	Error  string `json:"error"`
	Report struct {
		RecoveryTime time.Duration `json:"recovery_time_ns"`
		SwapTime     time.Duration `json:"swap_time_ns"`
		RolledBack   bool          `json:"rolled_back"`
	} `json:"report"`
}

// jobResult reads the result the Job's pod left. Nil when it left none that parses, as
// when the pod was killed before writing it.
func (r *DatabaseRestoreReconciler) jobResult(ctx context.Context, job *batchv1.Job) (*restoreResult, error) {
	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return nil, fmt.Errorf("list the pods of %s: %w", job.Name, err)
	}
	for _, pod := range pods.Items {
		for _, st := range pod.Status.ContainerStatuses {
			if st.State.Terminated == nil || st.State.Terminated.Message == "" {
				continue
			}
			var res restoreResult
			if err := json.Unmarshal([]byte(st.State.Terminated.Message), &res); err == nil {
				return &res, nil
			}
		}
	}
	return nil, nil
}

func (r *DatabaseRestoreReconciler) finish(dr *loopruntimev1.DatabaseRestore, res *restoreResult, jobFailed bool, jobMessage string) {
	dr.Status.CompletedAt = &metav1.Time{Time: r.now()}
	if res == nil {
		dr.Status.Phase = loopruntimev1.DatabaseRestoreFailed
		dr.Status.Reason = loopruntimev1.DatabaseRestoreReasonFailed
		dr.Status.Message = "the restore Job left no result: " + jobMessage
		return
	}
	dr.Status.RecoveryTime = &metav1.Duration{Duration: res.Report.RecoveryTime}
	dr.Status.SwapTime = &metav1.Duration{Duration: res.Report.SwapTime}
	dr.Status.RolledBack = res.Report.RolledBack
	if res.Reason == "" && !jobFailed {
		dr.Status.Phase = loopruntimev1.DatabaseRestoreSucceeded
		dr.Status.Reason = ""
		dr.Status.Message = fmt.Sprintf("%s is back at %s", dr.Spec.Database, dr.Spec.TargetTime.UTC().Format(time.RFC3339))
		return
	}
	dr.Status.Phase = loopruntimev1.DatabaseRestoreFailed
	dr.Status.Reason = knownReason(res.Reason)
	dr.Status.Message = res.Error
	if dr.Status.Message == "" {
		dr.Status.Message = jobMessage
	}
}

func knownReason(reason string) string {
	switch reason {
	case loopruntimev1.DatabaseRestoreReasonOutsideWindow, loopruntimev1.DatabaseRestoreReasonNoDatabase,
		loopruntimev1.DatabaseRestoreReasonInvalidDatabase, loopruntimev1.DatabaseRestoreReasonInterruptedSwap:
		return reason
	default:
		return loopruntimev1.DatabaseRestoreReasonFailed
	}
}

func jobFinished(job *batchv1.Job) (finished, failed bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return true, false
		case batchv1.JobFailed:
			return true, true
		}
	}
	return false, false
}

func jobFailureMessage(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}
	return "the Job finished"
}

func (r *DatabaseRestoreReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// databaseRestoreJob runs `restore database` once: no retry, since a restore that failed
// says why and a second run would hide it.
func databaseRestoreJob(dr *loopruntimev1.DatabaseRestore, cfg DatabaseRestoreConfig) *batchv1.Job {
	labels := map[string]string{
		"app.kubernetes.io/name":       "database-restore",
		"app.kubernetes.io/managed-by": "loop-runtime-platform-operator",
		LabelDatabaseRestore:           dr.Name,
		LabelDatabaseRestoreCluster:    dr.Spec.Cluster,
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: DatabaseRestoreJobName(dr.Name), Namespace: dr.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To[int32](0),
			// The recovery, the copy and the swap: the recovery is bounded by --timeout,
			// and the rest by this.
			ActiveDeadlineSeconds:   ptr.To(int64((timeout + 30*time.Minute).Seconds())),
			TTLSecondsAfterFinished: ptr.To(databaseRestoreJobTTL),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: DatabaseRestoreServiceAccount(dr.Spec.Cluster),
					RestartPolicy:      corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "restore",
						Image: cfg.Image,
						Args: []string{
							"restore", "database",
							"--database", dr.Spec.Database,
							"--target-time", dr.Spec.TargetTime.UTC().Format(time.RFC3339),
							"--cluster", dr.Spec.Cluster,
							"--namespace", dr.Namespace,
							"--timeout", timeout.String(),
							"--report-file", "/dev/termination-log",
						},
						// The root filesystem is read-only; HOME and TMPDIR point at the small
						// emptyDir, so a library that wants a cache or a scratch file finds one.
						Env:                      []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}, {Name: "TMPDIR", Value: "/tmp"}},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						VolumeMounts:             []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("50m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
							Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
					}},
					Volumes: []corev1.Volume{{
						Name:         "tmp",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("64Mi"))}},
					}},
				},
			},
		},
	}
}

// SetupDatabaseRestoreController registers the controller, unless cfg.Image is empty.
func SetupDatabaseRestoreController(mgr ctrl.Manager, cfg DatabaseRestoreConfig) error {
	if cfg.Image == "" {
		return nil
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&loopruntimev1.DatabaseRestore{}, reconcileloop.ForOption()).
		Owns(&batchv1.Job{}).
		Named("databaserestore").
		Complete(&DatabaseRestoreReconciler{
			Client: mgr.GetClient(),
			Reader: mgr.GetAPIReader(),
			Config: cfg,
		})
}
