// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/metrics"
)

const grantName = "tenant-postgres-1-read-only-reason"

func newGrant() *loopruntimev1.PostgresParameterGrant {
	return &loopruntimev1.PostgresParameterGrant{
		ObjectMeta: metav1.ObjectMeta{Name: grantName, Namespace: restoreNS, Generation: 1},
		Spec: loopruntimev1.PostgresParameterGrantSpec{
			Cluster: "tenant-postgres-1", Parameter: "loopscale.read_only_reason", Role: "loopdatabases_provisioner",
		},
	}
}

// grantHarness drives the reconciler with a clock the test moves.
type grantHarness struct {
	t   *testing.T
	r   *PostgresParameterGrantReconciler
	c   client.Client
	now time.Time
}

func newGrantHarness(t *testing.T, objs ...client.Object) *grantHarness {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(restoreScheme(t)).
		WithStatusSubresource(&loopruntimev1.PostgresParameterGrant{}).
		WithObjects(objs...).Build()
	h := &grantHarness{t: t, c: c, now: restoreClock}
	h.r = &PostgresParameterGrantReconciler{
		Client: c, Reader: c,
		Config: DatabaseRestoreConfig{Namespace: restoreNS, Image: "registry.example/loop-runtime-ops:develop-abc1234"},
		Now:    func() time.Time { return h.now },
	}
	return h
}

func (h *grantHarness) reconcile() ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: restoreNS, Name: grantName}})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (h *grantHarness) grant() loopruntimev1.PostgresParameterGrant {
	h.t.Helper()
	var g loopruntimev1.PostgresParameterGrant
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: restoreNS, Name: grantName}, &g); err != nil {
		h.t.Fatal(err)
	}
	return g
}

func (h *grantHarness) jobs() []batchv1.Job {
	h.t.Helper()
	var jobs batchv1.JobList
	if err := h.c.List(context.Background(), &jobs, client.InNamespace(restoreNS),
		client.MatchingLabels{LabelPostgresParameterGrant: grantName}); err != nil {
		h.t.Fatal(err)
	}
	return jobs.Items
}

// finish marks the grant's running Job done and leaves its pod's termination message, as the
// Job controller and loop-runtime-ops do.
func (h *grantHarness) finish(result string) {
	h.t.Helper()
	var running *batchv1.Job
	for _, j := range h.jobs() {
		if done, _ := jobFinished(&j); !done {
			running = j.DeepCopy()
		}
	}
	if running == nil {
		h.t.Fatal("no running Job to finish")
	}
	cond := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	message := fmt.Sprintf(`{"result":%q}`, result)
	if result != loopruntimev1.PostgresParameterGrantResultPresent && result != loopruntimev1.PostgresParameterGrantResultGranted {
		cond = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}
		message = fmt.Sprintf(`{"result":%q,"error":"role \"loopdatabases_provisioner\" does not exist"}`, result)
	}
	if result == "" {
		message = ""
	}
	running.Status.Conditions = []batchv1.JobCondition{cond}
	if err := h.c.Status().Update(context.Background(), running); err != nil {
		h.t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: running.Name + "-x7k2p", Namespace: restoreNS,
			Labels: map[string]string{"batch.kubernetes.io/job-name": running.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "grant", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
		}}},
	}
	if err := h.c.Create(context.Background(), pod); err != nil {
		h.t.Fatal(err)
	}
}

func readyOf(g loopruntimev1.PostgresParameterGrant) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, loopruntimev1.TypeReady)
}

// The check runs as a Job of loop-runtime-ops under the cluster's exec account, the one the
// cluster's chart already gives the restore Jobs: the operator itself never execs.
func TestParameterGrantChecksThroughAJobUnderTheClustersExecAccount(t *testing.T) {
	h := newGrantHarness(t, newGrant())

	h.reconcile()

	jobs := h.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	job := jobs[0]
	pod := job.Spec.Template.Spec
	if pod.ServiceAccountName != "tenant-postgres-1-database-restore" {
		t.Errorf("service account = %q, want the cluster's exec account", pod.ServiceAccountName)
	}
	args := strings.Join(pod.Containers[0].Args, " ")
	want := "grant parameter --cluster tenant-postgres-1 --namespace loop-runtime-tenant-databases " +
		"--parameter loopscale.read_only_reason --role loopdatabases_provisioner --report-file /dev/termination-log"
	if args != want {
		t.Errorf("args = %q\nwant  %q", args, want)
	}
	if *job.Spec.BackoffLimit != 0 || pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("the Job retries: backoffLimit=%d restartPolicy=%s", *job.Spec.BackoffLimit, pod.RestartPolicy)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished > 3600 {
		t.Errorf("ttlSecondsAfterFinished = %v, want at most an hour: a check runs every few minutes", job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.ActiveDeadlineSeconds == nil {
		t.Error("the Job has no deadline: a hung psql would block every later check")
	}
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Name != grantName {
		t.Errorf("owner references = %v", job.OwnerReferences)
	}
	g := h.grant()
	if g.Status.JobName != job.Name {
		t.Errorf("status.jobName = %q, want %q", g.Status.JobName, job.Name)
	}
	if c := readyOf(g); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != loopruntimev1.PostgresParameterGrantReasonChecking {
		t.Errorf("Ready = %+v, want Unknown/Checking before the first check finishes", c)
	}

	h.reconcile()
	if n := len(h.jobs()); n != 1 {
		t.Errorf("%d Jobs after a second pass while the first runs, want 1", n)
	}
}

func TestParameterGrantInPlaceIsReadyAndCheckedAgainLater(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	h.reconcile()
	h.finish(loopruntimev1.PostgresParameterGrantResultPresent)

	res := h.reconcile()

	g := h.grant()
	if c := readyOf(g); c == nil || c.Status != metav1.ConditionTrue || c.Reason != loopruntimev1.PostgresParameterGrantReasonGranted {
		t.Errorf("Ready = %+v, want True/Granted", c)
	}
	if g.Status.LastCheckedAt == nil || !g.Status.LastCheckedAt.Time.Equal(h.now) || g.Status.ObservedGeneration != 1 {
		t.Errorf("status = %+v, want lastCheckedAt now and observedGeneration 1", g.Status)
	}
	if g.Status.LastCorrectedAt != nil {
		t.Errorf("lastCorrectedAt = %v for a grant that was in place", g.Status.LastCorrectedAt)
	}
	if res.RequeueAfter != parameterGrantCheckInterval {
		t.Errorf("requeue after %s, want %s", res.RequeueAfter, parameterGrantCheckInterval)
	}
	if n := len(h.jobs()); n != 1 {
		t.Errorf("%d Jobs right after a check, want 1", n)
	}
	if v := testutil.ToFloat64(metrics.PostgresParameterGrantReady.WithLabelValues(restoreNS, grantName)); v != 1 {
		t.Errorf("ready gauge = %v, want 1", v)
	}

	// The check repeats on schedule: that is what brings a revoked privilege back.
	h.now = h.now.Add(parameterGrantCheckInterval)
	h.reconcile()
	if n := len(h.jobs()); n != 2 {
		t.Errorf("%d Jobs once the interval passed, want 2", n)
	}
}

// A REVOKE by hand: the next check grants again, and the status and a counter say so.
func TestParameterGrantRecordsACorrectedDrift(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	before := testutil.ToFloat64(metrics.PostgresParameterGrantCorrections.WithLabelValues(restoreNS, grantName))
	h.reconcile()
	h.finish(loopruntimev1.PostgresParameterGrantResultGranted)

	h.reconcile()

	g := h.grant()
	if c := readyOf(g); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True", c)
	}
	if g.Status.LastCorrectedAt == nil || !g.Status.LastCorrectedAt.Time.Equal(h.now) {
		t.Errorf("lastCorrectedAt = %v, want now", g.Status.LastCorrectedAt)
	}
	if got := testutil.ToFloat64(metrics.PostgresParameterGrantCorrections.WithLabelValues(restoreNS, grantName)); got != before+1 {
		t.Errorf("corrections = %v, want %v", got, before+1)
	}
}

// CloudNativePG creates managed roles after the cluster starts: a missing role is not ready,
// counts as a failure, and is looked at again soon rather than at the next interval.
func TestParameterGrantForAMissingRoleIsNotReadyAndRetriedSoon(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	before := testutil.ToFloat64(metrics.PostgresParameterGrantFailures.WithLabelValues(restoreNS, grantName, loopruntimev1.PostgresParameterGrantReasonRoleMissing))
	h.reconcile()
	h.finish(loopruntimev1.PostgresParameterGrantResultRoleMissing)

	res := h.reconcile()

	c := readyOf(h.grant())
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != loopruntimev1.PostgresParameterGrantReasonRoleMissing {
		t.Errorf("Ready = %+v, want False/RoleMissing", c)
	}
	if c != nil && !strings.Contains(c.Message, "does not exist") {
		t.Errorf("message %q does not carry the Job's error", c.Message)
	}
	if res.RequeueAfter != parameterGrantRetryInterval {
		t.Errorf("requeue after %s, want %s", res.RequeueAfter, parameterGrantRetryInterval)
	}
	if got := testutil.ToFloat64(metrics.PostgresParameterGrantFailures.WithLabelValues(restoreNS, grantName, loopruntimev1.PostgresParameterGrantReasonRoleMissing)); got != before+1 {
		t.Errorf("failures = %v, want %v", got, before+1)
	}
	if v := testutil.ToFloat64(metrics.PostgresParameterGrantReady.WithLabelValues(restoreNS, grantName)); v != 0 {
		t.Errorf("ready gauge = %v, want 0", v)
	}
}

func TestParameterGrantWhoseJobLeftNoResultFailed(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	h.reconcile()
	h.finish("")

	h.reconcile()

	if c := readyOf(h.grant()); c == nil || c.Status != metav1.ConditionFalse || c.Reason != loopruntimev1.PostgresParameterGrantReasonFailed {
		t.Errorf("Ready = %+v, want False/Failed", c)
	}
}

// A changed spec is checked at once, not at the next interval.
func TestParameterGrantChecksAChangedSpecAtOnce(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	h.reconcile()
	h.finish(loopruntimev1.PostgresParameterGrantResultPresent)
	h.reconcile()

	g := h.grant()
	g.Spec.Role = "another_role"
	// The API server bumps the generation on a spec change; the fake client does not.
	g.Generation++
	if err := h.c.Update(context.Background(), &g); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Second)
	h.reconcile()

	if n := len(h.jobs()); n != 2 {
		t.Fatalf("%d Jobs after the spec changed, want 2", n)
	}
	if c := readyOf(h.grant()); c == nil || c.Reason != loopruntimev1.PostgresParameterGrantReasonChecking {
		t.Errorf("Ready = %+v, want Checking until the new spec is checked", c)
	}
}

// Finished Jobs do not pile up: past the history limit the oldest go, whatever their TTL.
func TestParameterGrantKeepsAShortJobHistory(t *testing.T) {
	h := newGrantHarness(t, newGrant())
	for i := 0; i < parameterGrantJobHistory+3; i++ {
		h.reconcile()
		h.finish(loopruntimev1.PostgresParameterGrantResultPresent)
		h.reconcile()
		h.now = h.now.Add(parameterGrantCheckInterval)
	}

	jobs := h.jobs()
	if len(jobs) > parameterGrantJobHistory {
		t.Errorf("%d Jobs kept, want at most %d", len(jobs), parameterGrantJobHistory)
	}
	newest := h.grant().Status.JobName
	kept := false
	for _, j := range jobs {
		kept = kept || j.Name == newest
	}
	if !kept {
		t.Errorf("the newest Job %s was deleted", newest)
	}
}

func TestParameterGrantJobNameFitsAndOrdersByStart(t *testing.T) {
	long := strings.Repeat("g", 63)
	a := parameterGrantJobName(long, restoreClock)
	b := parameterGrantJobName(long, restoreClock.Add(time.Second))
	if len(a) > 63 {
		t.Errorf("%q is %d characters, more than a name and a label value hold", a, len(a))
	}
	if !(a < b) {
		t.Errorf("%q does not sort before %q, a later start", a, b)
	}
}
