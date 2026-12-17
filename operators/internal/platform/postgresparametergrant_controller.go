// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/metrics"
	"github.com/getloopscale/loop-runtime/operators/internal/reconcileloop"
)

// A PostgresParameterGrant is checked by a Job of `loop-runtime-ops grant parameter`, under the
// cluster's restore service account: that account already may exec into the database pods, and
// the operator itself never does. Each check is a new Job; the controller reads the result the
// Job leaves as its termination message, then starts the next check after an interval, or at
// once when the spec changed. The Ready condition keeps the last result while a later check runs,
// so a routine recheck does not flap it.

const (
	// LabelPostgresParameterGrant names the PostgresParameterGrant a Job checks.
	LabelPostgresParameterGrant = "runtime.getloopscale.com/parameter-grant"
	// annotationParameterGrantGeneration is the generation of the spec a Job checks.
	annotationParameterGrantGeneration = "runtime.getloopscale.com/parameter-grant-generation"

	parameterGrantCheckInterval = 10 * time.Minute
	parameterGrantRetryInterval = time.Minute
	parameterGrantJobHistory    = 3
	// parameterGrantJobTTL keeps a finished Job, and its pod's logs, for half an hour: checks run
	// every ten minutes, and the history limit removes older ones anyway.
	parameterGrantJobTTL = int32(30 * 60)
	// parameterGrantJobDeadline bounds one check, three psql calls and a GRANT.
	parameterGrantJobDeadline = int64(5 * 60)
)

// PostgresParameterGrantReconciler keeps PostgresParameterGrants in place.
//
// +kubebuilder:rbac:groups=runtime.getloopscale.com,namespace=loop-runtime-tenant-databases,resources=postgresparametergrants,verbs=get;list;watch
// +kubebuilder:rbac:groups=runtime.getloopscale.com,namespace=loop-runtime-tenant-databases,resources=postgresparametergrants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,namespace=loop-runtime-tenant-databases,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",namespace=loop-runtime-tenant-databases,resources=pods,verbs=get;list
type PostgresParameterGrantReconciler struct {
	client.Client
	// Reader reads Jobs and pods without the cache: pods are not cached, and a Job just created
	// has to be seen by the next pass so it is not created twice.
	Reader client.Reader
	Config DatabaseRestoreConfig
	Now    func() time.Time
}

// Reconcile checks one grant.
func (r *PostgresParameterGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var g loopruntimev1.PostgresParameterGrant
	if err := r.Get(ctx, req.NamespacedName, &g); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.PostgresParameterGrantReady.DeleteLabelValues(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	base := g.DeepCopy()

	jobs, err := r.jobs(ctx, &g)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(jobs) > 0 {
		newest := &jobs[len(jobs)-1]
		finished, failed := jobFinished(newest)
		if !finished {
			if g.Status.JobName != newest.Name {
				g.Status.JobName = newest.Name
				return ctrl.Result{RequeueAfter: parameterGrantRetryInterval}, r.patchStatus(ctx, &g, base)
			}
			// The Job's completion wakes the controller; the requeue is a backstop.
			return ctrl.Result{RequeueAfter: parameterGrantRetryInterval}, nil
		}
		if g.Status.CheckedJobName != newest.Name {
			return r.read(ctx, &g, base, newest, failed, jobs)
		}
	}
	return r.next(ctx, &g, base, jobs)
}

// read copies the result of a finished check into the status.
func (r *PostgresParameterGrantReconciler) read(ctx context.Context, g, base *loopruntimev1.PostgresParameterGrant,
	job *batchv1.Job, jobFailed bool, jobs []batchv1.Job) (ctrl.Result, error) {
	g.Status.JobName = job.Name
	g.Status.CheckedJobName = job.Name
	if job.Annotations[annotationParameterGrantGeneration] != strconv.FormatInt(g.Generation, 10) {
		// The check ran for a spec that has since changed: its result says nothing now.
		if err := r.patchStatus(ctx, g, base); err != nil {
			return ctrl.Result{}, err
		}
		return r.next(ctx, g, g.DeepCopy(), jobs)
	}

	res, err := r.jobResult(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := r.now()
	g.Status.LastCheckedAt = &metav1.Time{Time: now}
	g.Status.ObservedGeneration = g.Generation
	cond := metav1.Condition{Type: loopruntimev1.TypeReady, ObservedGeneration: g.Generation}
	switch {
	case res != nil && !jobFailed && res.Result == loopruntimev1.PostgresParameterGrantResultPresent:
		cond.Status, cond.Reason = metav1.ConditionTrue, loopruntimev1.PostgresParameterGrantReasonGranted
		cond.Message = fmt.Sprintf("%s may SET %s", g.Spec.Role, g.Spec.Parameter)
	case res != nil && !jobFailed && res.Result == loopruntimev1.PostgresParameterGrantResultGranted:
		cond.Status, cond.Reason = metav1.ConditionTrue, loopruntimev1.PostgresParameterGrantReasonGranted
		cond.Message = fmt.Sprintf("%s may SET %s; the last check found it missing and granted it", g.Spec.Role, g.Spec.Parameter)
		g.Status.LastCorrectedAt = &metav1.Time{Time: now}
		metrics.PostgresParameterGrantCorrections.WithLabelValues(g.Namespace, g.Name).Inc()
	case res != nil && res.Result == loopruntimev1.PostgresParameterGrantResultRoleMissing:
		cond.Status, cond.Reason = metav1.ConditionFalse, loopruntimev1.PostgresParameterGrantReasonRoleMissing
		cond.Message = firstNonEmpty(res.Error, jobFailureMessage(job))
	default:
		cond.Status, cond.Reason = metav1.ConditionFalse, loopruntimev1.PostgresParameterGrantReasonFailed
		if res != nil && res.Error != "" {
			cond.Message = res.Error
		} else {
			cond.Message = "the check Job left no result: " + jobFailureMessage(job)
		}
	}
	meta.SetStatusCondition(&g.Status.Conditions, cond)

	ready := 0.0
	if cond.Status == metav1.ConditionTrue {
		ready = 1
	} else {
		metrics.PostgresParameterGrantFailures.WithLabelValues(g.Namespace, g.Name, cond.Reason).Inc()
	}
	metrics.PostgresParameterGrantReady.WithLabelValues(g.Namespace, g.Name).Set(ready)
	log.FromContext(ctx).Info("parameter grant checked", "grant", g.Name, "ready", cond.Status, "reason", cond.Reason)

	if err := r.patchStatus(ctx, g, base); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.prune(ctx, jobs); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.wait(g, now)}, nil
}

// next starts a check when one is due, or asks to be woken when it will be.
func (r *PostgresParameterGrantReconciler) next(ctx context.Context, g, base *loopruntimev1.PostgresParameterGrant, jobs []batchv1.Job) (ctrl.Result, error) {
	now := r.now()
	stale := g.Status.ObservedGeneration != g.Generation || g.Status.LastCheckedAt == nil
	if !stale {
		if wait := r.wait(g, now); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}

	job := parameterGrantJob(g, r.Config, now)
	if err := controllerutil.SetControllerReference(g, job, r.Scheme()); err != nil {
		return ctrl.Result{}, fmt.Errorf("own the Job of %s: %w", g.Name, err)
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("create the Job of %s: %w", g.Name, err)
	}
	g.Status.JobName = job.Name
	if stale {
		meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{
			Type: loopruntimev1.TypeReady, Status: metav1.ConditionUnknown, ObservedGeneration: g.Generation,
			Reason:  loopruntimev1.PostgresParameterGrantReasonChecking,
			Message: fmt.Sprintf("checking whether %s may SET %s", g.Spec.Role, g.Spec.Parameter),
		})
	}
	if err := r.patchStatus(ctx, g, base); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.prune(ctx, append(jobs, *job)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: parameterGrantRetryInterval}, nil
}

// wait is how long until the next check is due: the interval after a grant in place, a minute
// after one that is not, since a missing role usually appears soon.
func (r *PostgresParameterGrantReconciler) wait(g *loopruntimev1.PostgresParameterGrant, now time.Time) time.Duration {
	if g.Status.LastCheckedAt == nil {
		return 0
	}
	interval := parameterGrantRetryInterval
	if meta.IsStatusConditionTrue(g.Status.Conditions, loopruntimev1.TypeReady) {
		interval = parameterGrantCheckInterval
	}
	return max(g.Status.LastCheckedAt.Add(interval).Sub(now), 0)
}

// jobs lists the grant's Jobs, oldest first: the name orders them by start.
func (r *PostgresParameterGrantReconciler) jobs(ctx context.Context, g *loopruntimev1.PostgresParameterGrant) ([]batchv1.Job, error) {
	var list batchv1.JobList
	if err := r.Reader.List(ctx, &list, client.InNamespace(g.Namespace),
		client.MatchingLabels{LabelPostgresParameterGrant: parameterGrantLabelValue(g.Name)}); err != nil {
		return nil, fmt.Errorf("list the Jobs of %s: %w", g.Name, err)
	}
	jobs := list.Items
	slices.SortFunc(jobs, func(a, b batchv1.Job) int { return strings.Compare(a.Name, b.Name) })
	return jobs, nil
}

// prune deletes the oldest finished Jobs past the history limit.
func (r *PostgresParameterGrantReconciler) prune(ctx context.Context, jobs []batchv1.Job) error {
	extra := len(jobs) - parameterGrantJobHistory
	for i := 0; i < len(jobs)-1 && extra > 0; i++ {
		if done, _ := jobFinished(&jobs[i]); !done {
			continue
		}
		err := r.Delete(ctx, &jobs[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the old Job %s: %w", jobs[i].Name, err)
		}
		extra--
	}
	return nil
}

// grantResult is what `loop-runtime-ops grant parameter` writes as its termination message
// (cmd/loop-runtime-ops/grant_subcmd.go).
type grantResult struct {
	Result string `json:"result"`
	Error  string `json:"error"`
}

// jobResult reads the result the Job's pod left. Nil when it left none that parses.
func (r *PostgresParameterGrantReconciler) jobResult(ctx context.Context, job *batchv1.Job) (*grantResult, error) {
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
			var res grantResult
			if err := json.Unmarshal([]byte(st.State.Terminated.Message), &res); err == nil && res.Result != "" {
				return &res, nil
			}
		}
	}
	return nil, nil
}

func (r *PostgresParameterGrantReconciler) patchStatus(ctx context.Context, g, base *loopruntimev1.PostgresParameterGrant) error {
	if err := r.Status().Patch(ctx, g, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("update the status of %s: %w", g.Name, err)
	}
	return nil
}

func (r *PostgresParameterGrantReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// parameterGrantJobName is the Job of a check that starts at start. The fixed-width time
// suffix makes the names of one grant sort by start, and the whole fits a label value.
func parameterGrantJobName(grant string, start time.Time) string {
	suffix := fmt.Sprintf("-%010d", start.Unix())
	prefix := "pgrant-" + grant
	if limit := 63 - len(suffix); len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-")
	}
	return prefix + suffix
}

// parameterGrantJob runs `grant parameter` once. It does not retry: the next check comes soon
// enough, and a failure stays visible in the status.
func parameterGrantJob(g *loopruntimev1.PostgresParameterGrant, cfg DatabaseRestoreConfig, start time.Time) *batchv1.Job {
	labels := map[string]string{
		"app.kubernetes.io/name":       "parameter-grant",
		"app.kubernetes.io/managed-by": "loop-runtime-platform-operator",
		LabelPostgresParameterGrant:    parameterGrantLabelValue(g.Name),
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: parameterGrantJobName(g.Name, start), Namespace: g.Namespace, Labels: labels,
			Annotations: map[string]string{annotationParameterGrantGeneration: strconv.FormatInt(g.Generation, 10)},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0),
			ActiveDeadlineSeconds:   ptr.To(parameterGrantJobDeadline),
			TTLSecondsAfterFinished: ptr.To(parameterGrantJobTTL),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: DatabaseRestoreServiceAccount(g.Spec.Cluster),
					RestartPolicy:      corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "grant",
						Image: cfg.Image,
						Args: []string{
							"grant", "parameter",
							"--cluster", g.Spec.Cluster,
							"--namespace", g.Namespace,
							"--parameter", g.Spec.Parameter,
							"--role", g.Spec.Role,
							"--report-file", "/dev/termination-log",
						},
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
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
							Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
					}},
					Volumes: []corev1.Volume{{
						Name:         "tmp",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("16Mi"))}},
					}},
				},
			},
		},
	}
}

// parameterGrantLabelValue is the grant's name as a label value, which holds 63 characters.
// The chart names grants well under that; a longer name is cut, and the cut is stable.
func parameterGrantLabelValue(name string) string {
	if len(name) > 63 {
		return strings.TrimRight(name[:63], "-.")
	}
	return name
}

// SetupPostgresParameterGrantController registers the controller, unless cfg.Image is empty:
// the checks run the same loop-runtime-ops image as restores.
func SetupPostgresParameterGrantController(mgr ctrl.Manager, cfg DatabaseRestoreConfig) error {
	if cfg.Image == "" {
		return nil
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&loopruntimev1.PostgresParameterGrant{}, reconcileloop.ForOption()).
		Owns(&batchv1.Job{}).
		Named("postgresparametergrant").
		Complete(&PostgresParameterGrantReconciler{
			Client: mgr.GetClient(),
			Reader: mgr.GetAPIReader(),
			Config: cfg,
		})
}
