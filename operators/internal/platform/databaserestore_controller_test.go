// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

const restoreNS = "loop-runtime-tenant-databases"

var restoreClock = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func restoreScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := loopruntimev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newRestore(name, cluster string, created time.Time) *loopruntimev1.DatabaseRestore {
	return &loopruntimev1.DatabaseRestore{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: restoreNS, CreationTimestamp: metav1.Time{Time: created}},
		Spec: loopruntimev1.DatabaseRestoreSpec{
			Cluster: cluster, Database: "db_abc123",
			TargetTime: metav1.Time{Time: restoreClock.Add(-time.Hour)},
		},
	}
}

func restoreReconciler(t *testing.T, objs ...client.Object) (*DatabaseRestoreReconciler, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(restoreScheme(t)).
		WithStatusSubresource(&loopruntimev1.DatabaseRestore{}).
		WithObjects(objs...).Build()
	return &DatabaseRestoreReconciler{
		Client: c, Reader: c,
		Config: DatabaseRestoreConfig{Namespace: restoreNS, Image: "registry.example/loop-runtime-ops:develop-abc1234", Timeout: 20 * time.Minute},
		Now:    func() time.Time { return restoreClock },
	}, c
}

func reconcileRestore(t *testing.T, r *DatabaseRestoreReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: restoreNS, Name: name}})
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	return res
}

func getRestore(t *testing.T, c client.Client, name string) loopruntimev1.DatabaseRestore {
	t.Helper()
	var dr loopruntimev1.DatabaseRestore
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: restoreNS, Name: name}, &dr); err != nil {
		t.Fatal(err)
	}
	return dr
}

func TestDatabaseRestoreRunsOneJobAsTheClustersRestoreAccount(t *testing.T) {
	r, c := restoreReconciler(t, newRestore("restore-a", "tenant-postgres-1", restoreClock.Add(-time.Minute)))

	reconcileRestore(t, r, "restore-a")

	var job batchv1.Job
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: restoreNS, Name: "dbrestore-restore-a"}, &job); err != nil {
		t.Fatalf("no Job: %v", err)
	}
	pod := job.Spec.Template.Spec
	if pod.ServiceAccountName != "tenant-postgres-1-database-restore" {
		t.Errorf("service account = %q", pod.ServiceAccountName)
	}
	if *job.Spec.BackoffLimit != 0 || pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("the Job retries: backoffLimit=%d restartPolicy=%s", *job.Spec.BackoffLimit, pod.RestartPolicy)
	}
	args := strings.Join(pod.Containers[0].Args, " ")
	want := "restore database --database db_abc123 --target-time 2026-12-04T11:00:00Z --cluster tenant-postgres-1 " +
		"--namespace loop-runtime-tenant-databases --timeout 20m0s --report-file /dev/termination-log"
	if args != want {
		t.Errorf("args = %q\nwant  %q", args, want)
	}
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Name != "restore-a" {
		t.Errorf("owner references = %v", job.OwnerReferences)
	}
	dr := getRestore(t, c, "restore-a")
	if dr.Status.Phase != loopruntimev1.DatabaseRestoreRunning || dr.Status.JobName != job.Name || dr.Status.StartedAt == nil {
		t.Errorf("status = %+v", dr.Status)
	}
}

// A cluster recovers one temporary copy at a time: a second restore of it waits, and
// does not start a Job, until the first one's Job finishes.
func TestDatabaseRestoreWaitsForTheRunningRestoreOfTheSameCluster(t *testing.T) {
	first := newRestore("restore-a", "tenant-postgres-1", restoreClock.Add(-2*time.Minute))
	second := newRestore("restore-b", "tenant-postgres-1", restoreClock.Add(-time.Minute))
	other := newRestore("restore-c", "tenant-postgres-2", restoreClock.Add(-time.Minute))
	r, c := restoreReconciler(t, first, second, other)

	reconcileRestore(t, r, "restore-a")
	res := reconcileRestore(t, r, "restore-b")
	reconcileRestore(t, r, "restore-c")

	dr := getRestore(t, c, "restore-b")
	if dr.Status.Phase != loopruntimev1.DatabaseRestorePending || !strings.Contains(dr.Status.Message, "restore-a") {
		t.Errorf("status of the second restore = %+v", dr.Status)
	}
	if res.RequeueAfter == 0 {
		t.Error("the waiting restore is not looked at again")
	}
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace(restoreNS)); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range jobs.Items {
		names = append(names, j.Name)
	}
	slices.Sort(names)
	if strings.Join(names, " ") != "dbrestore-restore-a dbrestore-restore-c" {
		t.Errorf("Jobs = %v, want one for restore-a and one for the other cluster", names)
	}
}

// Of two restores waiting for a cluster, the older one goes first.
func TestDatabaseRestoreStartsTheOldestWaitingRestoreFirst(t *testing.T) {
	older := newRestore("restore-old", "tenant-postgres-1", restoreClock.Add(-2*time.Minute))
	younger := newRestore("restore-new", "tenant-postgres-1", restoreClock.Add(-time.Minute))
	r, c := restoreReconciler(t, older, younger)

	reconcileRestore(t, r, "restore-new")

	if dr := getRestore(t, c, "restore-new"); dr.Status.Phase != loopruntimev1.DatabaseRestorePending {
		t.Errorf("the younger restore started first: %+v", dr.Status)
	}
}

func TestDatabaseRestoreRefusesATargetTimeThatIsNotInThePast(t *testing.T) {
	dr := newRestore("restore-a", "tenant-postgres-1", restoreClock)
	dr.Spec.TargetTime = metav1.Time{Time: restoreClock.Add(time.Minute)}
	r, c := restoreReconciler(t, dr)

	reconcileRestore(t, r, "restore-a")

	got := getRestore(t, c, "restore-a")
	if got.Status.Phase != loopruntimev1.DatabaseRestoreFailed || got.Status.Reason != loopruntimev1.DatabaseRestoreReasonOutsideWindow {
		t.Errorf("status = %+v", got.Status)
	}
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs); err != nil || len(jobs.Items) != 0 {
		t.Errorf("a Job was created for a future time: %v %v", jobs.Items, err)
	}
}

// finishedJob is the Job of restore-a as the Job controller leaves it, and its pod with
// the termination message loop-runtime-ops wrote.
func finishedJob(failed bool, message string) []client.Object {
	cond := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	if failed {
		cond = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "dbrestore-restore-a", Namespace: restoreNS,
			Labels: map[string]string{LabelDatabaseRestore: "restore-a", LabelDatabaseRestoreCluster: "tenant-postgres-1"}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{cond}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dbrestore-restore-a-x7k2p", Namespace: restoreNS,
			Labels: map[string]string{"batch.kubernetes.io/job-name": "dbrestore-restore-a"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  "restore",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
		}}},
	}
	return []client.Object{job, pod}
}

func runningRestore() *loopruntimev1.DatabaseRestore {
	dr := newRestore("restore-a", "tenant-postgres-1", restoreClock.Add(-5*time.Minute))
	dr.Status = loopruntimev1.DatabaseRestoreStatus{Phase: loopruntimev1.DatabaseRestoreRunning, JobName: "dbrestore-restore-a"}
	return dr
}

func TestDatabaseRestoreReportsTheJobsResult(t *testing.T) {
	objs := append(finishedJob(false,
		`{"reason":"","report":{"recovery_time_ns":45000000000,"swap_time_ns":2400000000,"rolled_back":false}}`),
		runningRestore())
	r, c := restoreReconciler(t, objs...)

	reconcileRestore(t, r, "restore-a")

	dr := getRestore(t, c, "restore-a")
	if dr.Status.Phase != loopruntimev1.DatabaseRestoreSucceeded || dr.Status.Reason != "" || dr.Status.CompletedAt == nil {
		t.Fatalf("status = %+v", dr.Status)
	}
	if dr.Status.RecoveryTime.Duration != 45*time.Second || dr.Status.SwapTime.Duration != 2400*time.Millisecond {
		t.Errorf("times = %v %v", dr.Status.RecoveryTime, dr.Status.SwapTime)
	}
}

// A refusal the customer can act on keeps its reason, so the console can say "pick
// another time" rather than "something failed".
func TestDatabaseRestoreKeepsTheReasonOfARefusal(t *testing.T) {
	objs := append(finishedJob(true,
		`{"reason":"outside_window","error":"target time outside the backup window: no completed backup of tenant-postgres-1 ended by 2026-12-04T11:00:00Z","report":{}}`),
		runningRestore())
	r, c := restoreReconciler(t, objs...)

	reconcileRestore(t, r, "restore-a")

	dr := getRestore(t, c, "restore-a")
	if dr.Status.Phase != loopruntimev1.DatabaseRestoreFailed || dr.Status.Reason != loopruntimev1.DatabaseRestoreReasonOutsideWindow ||
		!strings.Contains(dr.Status.Message, "no completed backup") {
		t.Errorf("status = %+v", dr.Status)
	}
}

// A pod killed before it wrote its result still ends the restore, as a failure that says
// what the Job reported.
func TestDatabaseRestoreFailsWhenTheJobLeftNoResult(t *testing.T) {
	objs := append(finishedJob(true, "panic: runtime error\ngoroutine 1 [running]:"), runningRestore())
	r, c := restoreReconciler(t, objs...)

	reconcileRestore(t, r, "restore-a")

	dr := getRestore(t, c, "restore-a")
	if dr.Status.Phase != loopruntimev1.DatabaseRestoreFailed || dr.Status.Reason != loopruntimev1.DatabaseRestoreReasonFailed ||
		!strings.Contains(dr.Status.Message, "BackoffLimitExceeded") {
		t.Errorf("status = %+v", dr.Status)
	}
}

func TestDatabaseRestoreLeavesAFinishedRestoreAlone(t *testing.T) {
	dr := newRestore("restore-a", "tenant-postgres-1", restoreClock.Add(-time.Hour))
	dr.Status = loopruntimev1.DatabaseRestoreStatus{Phase: loopruntimev1.DatabaseRestoreSucceeded}
	r, c := restoreReconciler(t, dr)

	reconcileRestore(t, r, "restore-a")

	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs); err != nil || len(jobs.Items) != 0 {
		t.Errorf("a finished restore started a Job: %v %v", jobs.Items, err)
	}
}

func TestDatabaseRestoreJobNameFitsALabelValue(t *testing.T) {
	name := DatabaseRestoreJobName(strings.Repeat("r", 80))
	if len(name) > 63 || strings.HasSuffix(name, "-") {
		t.Errorf("job name %q (%d characters)", name, len(name))
	}
}
