// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package workflowrun_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/workflowrun"
)

// One API server for the package; each test takes its own Run namespace. No
// kube-controller-manager runs: the tests play the Job controller (its conditions) and the
// garbage collector, so each step of the operator is seen on its own.
var (
	cell     *celltest.Cell
	agent    client.Client
	operator client.Client
	registry client.Client
	nsSeq    atomic.Int32
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	t := &mainT{}
	defer t.cleanup()
	cell = celltest.Start(t)
	agent = cell.As(t, celltest.ServiceAccount(celltest.AgentSA))
	operator = cell.As(t, celltest.ServiceAccount(celltest.OperatorSA))
	registry = cell.As(t, celltest.ServiceAccount(celltest.RegistrySA))
	gate := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: config.GateService.Namespace, Name: config.GateService.Name},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: config.GatePort}}},
	}
	if err := cell.Admin.Create(context.Background(), gate); err != nil {
		t.Fatalf("create the run gate's Service: %v", err)
	}
	gateIP = gate.Spec.ClusterIP
	if t.failed {
		return 1
	}
	return m.Run()
}

// mainT lets TestMain start the shared API server with the helpers tests use.
type mainT struct {
	testing.TB
	failed   bool
	cleanups []func()
}

func (t *mainT) Helper()                         {}
func (t *mainT) Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
func (t *mainT) Cleanup(f func())                { t.cleanups = append(t.cleanups, f) }
func (t *mainT) Errorf(format string, args ...any) {
	t.failed = true
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
func (t *mainT) Fatal(args ...any) { t.Fatalf("%s", fmt.Sprint(args...)) }
func (t *mainT) Fatalf(format string, args ...any) {
	t.Errorf(format, args...)
	t.cleanup()
	os.Exit(1)
}
func (t *mainT) cleanup() {
	for i := len(t.cleanups) - 1; i >= 0; i-- {
		t.cleanups[i]()
	}
	t.cleanups = nil
}

// runNamespace creates a Run namespace of the test environment, as the tenant controller
// does, with its parameter, and waits until the policies read it.
func runNamespace(t *testing.T, role loopruntimev1.NamespaceRole) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("shop-production-run-%d", nsSeq.Add(1))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		"runtime.getloopscale.com/delivery-namespace": "true",
		"runtime.getloopscale.com/environment":        identity.EnvironmentUID,
		"runtime.getloopscale.com/tenant":             identity.TenantID,
		"policy.sigstore.dev/include":                 "true",
	}}}
	if err := registry.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	param := &loopruntimev1.CellEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.CellEnvironmentParameterName, Namespace: name},
		Spec: loopruntimev1.CellEnvironmentSpec{
			Identity: identity, CellID: "cell-0", Epoch: 1, NamespaceUID: string(ns.UID), Role: role,
			ExecutionProfile: profile,
			Limits: loopruntimev1.EnvironmentLimits{
				MaxReplicas: 1, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
				ContainerEphemeralStorage: resource.MustParse("1Gi"),
			},
			References: loopruntimev1.AuthorizedReferences{Secrets: []string{"app-env"}},
		},
	}
	if err := registry.Create(ctx, param); err != nil {
		t.Fatal(err)
	}
	// The policies read the parameter from the API server's informers: wait until a dry
	// run of the agent's write passes.
	probe := workflowRun(name, snapshot(nil))
	probe.UID, probe.Finalizers = "", []string{loopruntimev1.RunFinalizer}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := agent.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		if err == nil || role != loopruntimev1.NamespaceRoleRun && strings.Contains(err.Error(), "belongs in the Run namespace") {
			return name
		}
		if time.Now().After(deadline) {
			t.Fatalf("the policies never admitted a run in %s: %v", name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// createRun writes the WorkflowRun as the agent does.
func createRun(t *testing.T, ns string, edit func(*loopruntimev1.WorkflowRun)) *loopruntimev1.WorkflowRun {
	t.Helper()
	wr := workflowRun(ns, snapshot(nil))
	wr.UID, wr.Finalizers = "", []string{loopruntimev1.RunFinalizer}
	if edit != nil {
		edit(wr)
	}
	if err := agent.Create(context.Background(), wr); err != nil {
		t.Fatal(err)
	}
	return wr
}

// policy stands in for the network policy check: it refuses the namespaces in drift.
type policy struct{ drift map[string]bool }

func (p policy) Verify(_ context.Context, ns string) error {
	if p.drift[ns] {
		return errors.New("the namespace's network policies drifted: an extra egress rule")
	}
	return nil
}

var drifted = map[string]bool{}

func reconciler() *workflowrun.Reconciler {
	return &workflowrun.Reconciler{Client: operator, Reader: operator, Config: config, Policy: policy{drift: drifted}}
}

// step runs one reconcile of the run, as the operator.
func step(t *testing.T, wr *loopruntimev1.WorkflowRun) {
	t.Helper()
	if _, err := reconciler().Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wr)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func getRun(t *testing.T, wr *loopruntimev1.WorkflowRun) *loopruntimev1.WorkflowRun {
	t.Helper()
	got := &loopruntimev1.WorkflowRun{}
	if err := cell.Admin.Get(context.Background(), client.ObjectKeyFromObject(wr), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func jobAtName(t *testing.T, ns string) *batchv1.Job {
	t.Helper()
	job := &batchv1.Job{}
	err := cell.Admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: loopruntimev1.RunObjectName(runID)}, job)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// finish plays the Job controller: the Job reaches a terminal condition.
func finish(t *testing.T, job *batchv1.Job, cond batchv1.JobConditionType) {
	t.Helper()
	now := metav1.Now()
	job.Status.StartTime = &now
	if cond == batchv1.JobComplete {
		job.Status.CompletionTime = &now
		job.Status.Succeeded = 1
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now})
	} else {
		job.Status.Failed = 1
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now})
	}
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: cond, Status: corev1.ConditionTrue, LastTransitionTime: now})
	if err := cell.Admin.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

// release plays the end of a run: whoever holds the condition finalizer lets the Job go.
func dropFinalizers(t *testing.T, job *batchv1.Job) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
	if err := cell.Admin.Patch(context.Background(), job, patch); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// Create, AdoptOnce and Release (WorkflowRun.tla): the operator creates the Job suspended,
// persists its UID, and only then lets it run. JobOwnedByRun: the Job is the WorkflowRun's.
func TestTheOperatorReleasesOnlyTheJobItPersisted(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)

	step(t, wr)
	job := jobAtName(t, ns)
	if job == nil || !*job.Spec.Suspend {
		t.Fatalf("the first step leaves %v, want the Job suspended", job)
	}
	run := getRun(t, wr)
	if owner := metav1.GetControllerOf(job); owner == nil || owner.UID != run.UID {
		t.Fatalf("the Job's controller is %+v, want the WorkflowRun %s", owner, run.UID)
	}
	if run.Status.JobUID != "" {
		t.Fatal("the Job was persisted in the step that created it")
	}

	step(t, wr)
	if run = getRun(t, wr); run.Status.JobUID != string(job.UID) || run.Status.Released {
		t.Fatalf("the second step persists %q (released %v), want %s, not released", run.Status.JobUID, run.Status.Released, job.UID)
	}
	if job = jobAtName(t, ns); !*job.Spec.Suspend {
		t.Fatal("the Job runs before it was persisted")
	}

	step(t, wr)
	if job = jobAtName(t, ns); *job.Spec.Suspend {
		t.Fatal("the persisted Job is not released")
	}
	if run = getRun(t, wr); !run.Status.Released {
		t.Fatal("the release is not recorded")
	}
	step(t, wr)
	if again := jobAtName(t, ns); again.UID != job.UID {
		t.Fatalf("a later step replaced Job %s by %s", job.UID, again.UID)
	}
}

// A run whose namespace's network policies are not the platform's is never released.
func TestARunIsNotReleasedIntoANamespaceWhosePoliciesDrifted(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	drifted[ns] = true
	wr := createRun(t, ns, nil)
	for range 2 {
		step(t, wr)
	}
	for range 2 {
		_, err := reconciler().Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wr)})
		if err == nil || !strings.Contains(err.Error(), "drifted") {
			t.Fatalf("the release in a drifted namespace answered %v, want the drift", err)
		}
	}
	if job := jobAtName(t, ns); job == nil || !*job.Spec.Suspend {
		t.Fatal("the Job was released into a namespace whose policies drifted")
	}
	if run := getRun(t, wr); run.Status.JobUID == "" || run.Status.Released {
		t.Fatalf("status %+v, want the Job persisted and not released", run.Status)
	}
}

// A create whose answer was lost: the Job the WorkflowRun controls is already at the name.
// The operator adopts it and creates no other.
func TestAJobWhoseCreateAnswerWasLostIsAdoptedNotCreatedAgain(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	run := getRun(t, wr)
	snap, err := workflowrun.ParseSnapshot(run)
	if err != nil {
		t.Fatal(err)
	}
	early := workflowrun.RenderJob(run, snap, profile, config, gateIP)
	if err := operator.Create(context.Background(), early); err != nil {
		t.Fatal(err)
	}
	step(t, wr)
	if run = getRun(t, wr); run.Status.JobUID != string(early.UID) {
		t.Fatalf("persisted %q, want the Job already at the name %s", run.Status.JobUID, early.UID)
	}
}

// A Job the WorkflowRun controls that runs before it was persisted was not let run by the
// operator: it is never adopted.
func TestARunningJobThatWasNeverPersistedIsNotAdopted(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	run := getRun(t, wr)
	snap, err := workflowrun.ParseSnapshot(run)
	if err != nil {
		t.Fatal(err)
	}
	running := workflowrun.RenderJob(run, snap, profile, config, gateIP)
	running.Spec.Suspend = ptrTo(false)
	if err := operator.Create(context.Background(), running); err != nil {
		t.Fatal(err)
	}
	step(t, wr)
	if run = getRun(t, wr); run.Status.JobUID != "" {
		t.Fatalf("adopted the unsuspended Job %s", run.Status.JobUID)
	}
}

func ptrTo[T any](v T) *T { return &v }

// AdoptOnce and CancelChecksName (M08): a Job at the run's name that the WorkflowRun does not
// control is never persisted, released or deleted, not even by the stop.
func TestAForeignJobAtTheRunsNameIsLeftAlone(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	run := getRun(t, wr)
	snap, err := workflowrun.ParseSnapshot(run)
	if err != nil {
		t.Fatal(err)
	}
	foreign := workflowrun.RenderJob(run, snap, profile, config, gateIP)
	foreign.OwnerReferences, foreign.Finalizers = nil, nil
	if err := cell.Admin.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		step(t, wr)
	}
	if run = getRun(t, wr); run.Status.JobUID != "" {
		t.Fatalf("persisted the foreign Job %s", run.Status.JobUID)
	}
	if job := jobAtName(t, ns); job.UID != foreign.UID || !*job.Spec.Suspend {
		t.Fatal("the foreign Job was replaced or released")
	}
	stop(t, wr)
	step(t, wr)
	if job := jobAtName(t, ns); job == nil || job.DeletionTimestamp != nil {
		t.Fatal("the stop deleted a Job the run does not control")
	}
}

func stop(t *testing.T, wr *loopruntimev1.WorkflowRun) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))
	if err := agent.Patch(context.Background(), &loopruntimev1.WorkflowRun{ObjectMeta: wr.ObjectMeta}, patch); err != nil {
		t.Fatal(err)
	}
}

// StopKeepsCond and CollectKeepsCond: the stop deletes the persisted Job in the foreground
// under its UID, and the condition finalizer keeps it readable; a condition it reaches while
// it terminates is still copied (M16), and the operator never lets the Job go itself.
func TestTheStopDeletesTheJobAndKeepsItsCondition(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	for range 3 {
		step(t, wr)
	}
	stop(t, wr)
	step(t, wr)
	job := jobAtName(t, ns)
	if job == nil || job.DeletionTimestamp == nil {
		t.Fatalf("the stop left the Job %v undeleted", job)
	}
	if !contains(job.Finalizers, loopruntimev1.RunJobFinalizer) || !contains(job.Finalizers, metav1.FinalizerDeleteDependents) {
		t.Fatalf("the Job is deleted with finalizers %v, want the condition finalizer and the foreground deletion", job.Finalizers)
	}
	finish(t, job, batchv1.JobFailed)
	step(t, wr)
	run := getRun(t, wr)
	if c := run.Status.JobCondition; c == nil || c.Type != loopruntimev1.JobTerminalFailed || c.JobUID != string(job.UID) {
		t.Fatalf("the condition of the terminating Job is %+v, want Failed of %s", c, job.UID)
	}
	step(t, wr)
	if got := jobAtName(t, ns); got == nil || !contains(got.Finalizers, loopruntimev1.RunJobFinalizer) {
		t.Fatal("the operator let the Job go before the API held its condition")
	}
}

// M16: a Job that ends is not deleted before its condition is in the status, and the
// condition written stays.
func TestTheConditionIsCopiedBeforeAnythingDeletesTheJob(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	for range 3 {
		step(t, wr)
	}
	finish(t, jobAtName(t, ns), batchv1.JobComplete)
	stop(t, wr)
	step(t, wr)
	run := getRun(t, wr)
	if c := run.Status.JobCondition; c == nil || c.Type != loopruntimev1.JobTerminalComplete {
		t.Fatalf("the condition is %+v after the first step, want Complete", c)
	}
	if job := jobAtName(t, ns); job.DeletionTimestamp != nil {
		t.Fatal("the step that copied the condition also deleted the Job")
	}
	step(t, wr)
	if job := jobAtName(t, ns); job.DeletionTimestamp == nil {
		t.Fatal("the stop did not delete the Job once its condition was held")
	}
	other := run.DeepCopy()
	other.Status.JobCondition.Type = loopruntimev1.JobTerminalFailed
	if err := operator.Status().Update(context.Background(), other); err == nil {
		t.Fatal("the condition was rewritten")
	}
}

// JobLost: a persisted Job that went is never created again.
func TestALostJobIsNeverCreatedAgain(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	for range 3 {
		step(t, wr)
	}
	job := jobAtName(t, ns)
	if err := cell.Admin.Delete(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	dropFinalizers(t, job)
	if jobAtName(t, ns) != nil {
		t.Fatal("the Job is still there")
	}
	for range 3 {
		step(t, wr)
	}
	if again := jobAtName(t, ns); again != nil {
		t.Fatalf("the lost Job was created again as %s", again.UID)
	}
}

// A run stopped before its Job exists gets none.
func TestARunStoppedBeforeItsJobGetsNone(t *testing.T) {
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, func(wr *loopruntimev1.WorkflowRun) { wr.Spec.Stop = true })
	for range 2 {
		step(t, wr)
	}
	if job := jobAtName(t, ns); job != nil {
		t.Fatal("a stopped run got a Job")
	}
}

// The contract of the two identities on a WorkflowRun: the agent writes it, only in the Run
// namespace of its environment, held by the reservation finalizer; the operator writes only
// its status.
func TestEachIdentityWritesOnlyItsPartOfARun(t *testing.T) {
	ctx := context.Background()
	app := runNamespace(t, loopruntimev1.NamespaceRoleApp)
	inApp := workflowRun(app, snapshot(nil))
	inApp.UID, inApp.Finalizers = "", []string{loopruntimev1.RunFinalizer}
	expectRefused(t, "the agent writes a run into an App namespace", agent.Create(ctx, inApp), "belongs in the Run namespace")

	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	foreign := workflowRun(ns, snapshot(nil))
	foreign.UID, foreign.Finalizers = "", []string{loopruntimev1.RunFinalizer}
	foreign.Spec.Identity.EnvironmentUID = "0c000000-0000-4000-8000-0000000000b2"
	expectRefused(t, "the agent writes another environment's run", agent.Create(ctx, foreign), "names another tenant")
	bare := workflowRun(ns, snapshot(nil))
	bare.UID = ""
	expectRefused(t, "the agent writes a run without the reservation finalizer", agent.Create(ctx, bare), "reservation finalizer alone")

	wr := createRun(t, ns, nil)
	run := getRun(t, wr)
	run.Status.JobUID = "job-by-agent"
	if err := agent.Status().Update(ctx, run); !apierrors.IsForbidden(err) {
		t.Fatalf("the agent wrote a run's status: %v", err)
	}
	run = getRun(t, wr)
	run.Spec.Stop = true
	if err := operator.Update(ctx, run); !apierrors.IsForbidden(err) {
		t.Fatalf("the operator stopped a run: %v", err)
	}
	run = getRun(t, wr)
	run.Finalizers = append(run.Finalizers, "example.com/other")
	expectRefused(t, "the agent adds a finalizer", agent.Update(ctx, run), "only to release it")
	if err := operator.Delete(ctx, getRun(t, wr)); !apierrors.IsForbidden(err) {
		t.Fatalf("the operator deleted a run: %v", err)
	}
	run = getRun(t, wr)
	run.Finalizers = nil
	if err := agent.Update(ctx, run); err != nil {
		t.Fatalf("the agent releases the run: %v", err)
	}
}

// The agent writes a run's Job and pods only to remove the run's finalizers
// (loop-runtime-run-finalizers).
func TestTheAgentOnlyLetsGoOfTheRunsFinalizers(t *testing.T) {
	ctx := context.Background()
	ns := runNamespace(t, loopruntimev1.NamespaceRoleRun)
	wr := createRun(t, ns, nil)
	step(t, wr)
	job := jobAtName(t, ns)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job.Name + "-abcde", Labels: map[string]string{loopruntimev1.LabelRunID: runID},
			Finalizers: []string{loopruntimev1.RunPodFinalizer, "example.com/other"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "run", Image: appImage}}},
	}
	if err := cell.Admin.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	patch := func(obj client.Object, body string) error {
		return agent.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(body)))
	}
	expectRefused(t, "the agent relabels the Job", patch(job, `{"metadata":{"labels":{"example.com/x":"y"}}}`), "changes nothing of a run's pod or Job")
	expectRefused(t, "the agent unsuspends the Job", patch(job, `{"spec":{"suspend":false}}`), "changes nothing of a run's pod or Job")
	expectRefused(t, "the agent adds a finalizer to the pod", patch(pod, `{"metadata":{"finalizers":["runtime.getloopscale.com/run-outcome","example.com/other","example.com/more"]}}`), "only removes the run's")
	expectRefused(t, "the agent removes another finalizer from the pod", patch(pod, `{"metadata":{"finalizers":["runtime.getloopscale.com/run-outcome"]}}`), "only removes the run's")
	if err := agent.Delete(ctx, pod); !apierrors.IsForbidden(err) {
		t.Fatalf("the agent deleted a run's pod: %v", err)
	}
	if err := patch(pod, `{"metadata":{"finalizers":["example.com/other"]}}`); err != nil {
		t.Fatalf("the agent lets go of the pod's outcome finalizer: %v", err)
	}
	if err := patch(job, `{"metadata":{"finalizers":null}}`); err != nil {
		t.Fatalf("the agent lets go of the Job's condition finalizer: %v", err)
	}
}

func expectRefused(t *testing.T, what string, err error, detail string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), detail) {
		t.Fatalf("%s: %v, want a refusal that says %q", what, err, detail)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
