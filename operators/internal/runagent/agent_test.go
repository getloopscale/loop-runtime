// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package runagent_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/runagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const (
	runID    = "5f0c9e3a-7a7e-4d4b-9a51-0c4f7c1f0d11"
	runNS    = "shop-production-run"
	platform = "loop-runtime-system"
	node     = "node-a"
)

var identity = loopruntimev1.EnvironmentIdentity{TenantID: "tn-runs-a", ProjectID: "proj-shop-a", EnvironmentUID: "0c000000-0000-4000-8000-0000000000a1"}

// gateway is the cell gateway: the due commands and open runs it holds, and the outcome it
// gives each report, in order; the last one repeats.
type gateway struct {
	due      []cellapi.RunCommand
	open     []cellapi.OpenRun
	outcomes []string
	acks     []cellapi.RunAcknowledgement
	reports  []cellapi.RunReport
}

func (g *gateway) RunsDue(context.Context, int32) ([]cellapi.RunCommand, error) { return g.due, nil }

func (g *gateway) AcknowledgeRun(_ context.Context, id string, ack cellapi.RunAcknowledgement) error {
	if id != runID {
		return errors.New("another run")
	}
	g.acks = append(g.acks, ack)
	return nil
}

func (g *gateway) RunsOpen(_ context.Context, after string, batch int32) ([]cellapi.OpenRun, error) {
	var out []cellapi.OpenRun
	for _, o := range g.open {
		if o.RunID > after && int32(len(out)) < batch {
			out = append(out, o)
		}
	}
	return out, nil
}

func (g *gateway) ReportRun(_ context.Context, _ string, r cellapi.RunReport) (string, error) {
	g.reports = append(g.reports, r)
	return g.outcomes[min(len(g.reports), len(g.outcomes))-1], nil
}

func snapshot() ([]byte, string) {
	s := []byte(`{"version":1,"component":"worker"}`)
	sum := sha256.Sum256(s)
	return s, hex.EncodeToString(sum[:])
}

func create() cellapi.RunCommand {
	snap, digest := snapshot()
	return cellapi.RunCommand{
		RunID: runID, TenantID: identity.TenantID, WorkflowID: "9a1f0c3e-1111-4222-8333-444455556666", Stage: 1, Attempt: 1,
		EnvironmentUID: identity.EnvironmentUID, Component: "worker", Generation: cellapi.RunGenerationCreate,
		ActiveDeadlineSeconds: 600, DeadlineSlotMillis: 10000, Snapshot: snap, SnapshotDigest: digest,
	}
}

func registration() *loopruntimev1.EnvironmentRegistration {
	return &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform, Name: "shop-production"},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{Identity: identity, CellID: "cell-0", Epoch: 1, Namespaces: []loopruntimev1.AuthorizedNamespace{
			{Name: "shop-production", UID: "ns-app", Role: loopruntimev1.NamespaceRoleApp},
			{Name: runNS, UID: "ns-run", Role: loopruntimev1.NamespaceRoleRun},
		}},
	}
}

func newCluster(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	objs = append(objs, registration(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}})
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&loopruntimev1.WorkflowRun{}).WithInterceptorFuncs(funcs).Build()
}

func newAgent(t *testing.T, c client.Client, g *gateway) *runagent.Agent {
	t.Helper()
	a, err := runagent.New(runagent.Config{
		CellID: "cell-0", PlatformNamespace: platform, Gateway: g, Reader: c, Writer: c, Batch: 10, Interval: time.Second,
		Now: func() time.Time { return time.UnixMilli(123_456) }, Log: logr.Discard(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func workflowRun(t *testing.T, c client.Client) *loopruntimev1.WorkflowRun {
	t.Helper()
	wr := &loopruntimev1.WorkflowRun{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: runNS, Name: loopruntimev1.RunObjectName(runID)}, wr)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return wr
}

// A run with its WorkflowRun, the Job it persisted and one pod of that Job.
func running(t *testing.T, edit func(*loopruntimev1.WorkflowRun, *batchv1.Job, *corev1.Pod)) []client.Object {
	t.Helper()
	snap, digest := snapshot()
	name := loopruntimev1.RunObjectName(runID)
	wr := &loopruntimev1.WorkflowRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: name, UID: "wr-1", Labels: map[string]string{loopruntimev1.LabelRunID: runID},
			Finalizers: []string{loopruntimev1.RunFinalizer}},
		Spec:   loopruntimev1.WorkflowRunSpec{RunID: runID, Identity: identity, Component: "worker", Snapshot: snap, SnapshotDigest: digest},
		Status: loopruntimev1.WorkflowRunStatus{JobUID: "job-1", Released: true},
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: name, UID: "job-1", Finalizers: []string{loopruntimev1.RunJobFinalizer},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "runtime.getloopscale.com/v1", Kind: "WorkflowRun", Name: name, UID: wr.UID, Controller: ptr.To(true)}}}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: name + "-abcde", UID: "pod-1", Labels: map[string]string{loopruntimev1.LabelRunID: runID},
			Finalizers:      []string{loopruntimev1.RunPodFinalizer},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: name, UID: job.UID, Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{NodeName: node},
	}
	if edit != nil {
		edit(wr, job, pod)
	}
	return []client.Object{wr, job, pod}
}

func round(t *testing.T, a *runagent.Agent) {
	t.Helper()
	if err := a.Round(context.Background()); err != nil {
		t.Fatalf("round: %v", err)
	}
}

// AgentCreate (WorkflowRun.tla): the create writes the WorkflowRun in the environment's Run
// namespace, held by the reservation finalizer, and acknowledges under its UID. A create
// whose acknowledgement was lost finds the same WorkflowRun again.
func TestTheCreateWritesOneWorkflowRunAndAcknowledgesItsUID(t *testing.T) {
	c := newCluster(t, interceptor.Funcs{})
	// The run holds its reservation from its start: it is open before the cell acknowledged it.
	g := &gateway{due: []cellapi.RunCommand{create()}, open: []cellapi.OpenRun{{RunID: runID, Generation: 1}}, outcomes: []string{cellapi.OutcomeAccepted}}
	a := newAgent(t, c, g)
	round(t, a)
	round(t, a)
	wr := workflowRun(t, c)
	if wr == nil || wr.Spec.RunID != runID || wr.Spec.Identity != identity || !slices.Equal(wr.Finalizers, []string{loopruntimev1.RunFinalizer}) {
		t.Fatalf("wrote %+v", wr)
	}
	if len(g.acks) != 2 || g.acks[0] != g.acks[1] || g.acks[0] != (cellapi.RunAcknowledgement{Generation: 1, WorkflowRunUID: string(wr.UID)}) {
		t.Fatalf("acknowledged %+v, want generation 1 under %s twice", g.acks, wr.UID)
	}
}

// A command the agent cannot apply as the API meant it stays unacknowledged, and the round
// says why.
func TestACommandTheAgentRefusesStaysUnacknowledged(t *testing.T) {
	bad := create()
	bad.SnapshotDigest = strings.Repeat("0", 64)
	other := create()
	other.EnvironmentUID = "0c000000-0000-4000-8000-0000000000b2"
	for name, cmd := range map[string]cellapi.RunCommand{"a snapshot that is not its digest's": bad, "an environment with no Run namespace": other} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, interceptor.Funcs{})
			g := &gateway{due: []cellapi.RunCommand{cmd}}
			err := newAgent(t, c, g).Round(context.Background())
			if !errors.Is(err, runagent.ErrRefused) || len(g.acks) != 0 || workflowRun(t, c) != nil {
				t.Fatalf("round %v, acks %+v, wrote %v", err, g.acks, workflowRun(t, c))
			}
		})
	}
}

// AgentStop: the stop sets the WorkflowRun's stop and acknowledges under its UID; with the
// WorkflowRun gone it acknowledges with none.
func TestTheStopIsAcknowledgedUnderTheUIDItWasWrittenTo(t *testing.T) {
	stop := create()
	stop.Generation, stop.BoundJobUID = cellapi.RunGenerationStop, "job-1"
	c := newCluster(t, interceptor.Funcs{}, running(t, nil)...)
	g := &gateway{due: []cellapi.RunCommand{stop}}
	round(t, newAgent(t, c, g))
	if wr := workflowRun(t, c); !wr.Spec.Stop || len(g.acks) != 1 || g.acks[0].WorkflowRunUID != "wr-1" {
		t.Fatalf("stop %v, acks %+v, want the stop acknowledged under wr-1", wr.Spec.Stop, g.acks)
	}

	gone := newCluster(t, interceptor.Funcs{})
	g = &gateway{due: []cellapi.RunCommand{stop}}
	round(t, newAgent(t, gone, g))
	if len(g.acks) != 1 || g.acks[0] != (cellapi.RunAcknowledgement{Generation: 2}) {
		t.Fatalf("acks %+v, want generation 2 with no WorkflowRun", g.acks)
	}
}

// #1361: a report the API answers ahead of its acknowledgement leaves no state on either
// side. The agent reports the latest fact again in every round, each time under a new ID,
// with no attempt budget, and lets go of the pod's finalizer only once a report was
// accepted.
func TestRunFactAcceptedAfterReportsArriveAheadOutOfOrder(t *testing.T) {
	objs := running(t, func(_ *loopruntimev1.WorkflowRun, _ *batchv1.Job, pod *corev1.Pod) {
		pod.Status.Phase = corev1.PodSucceeded
	})
	c := newCluster(t, interceptor.Funcs{}, objs...)
	g := &gateway{
		open:     []cellapi.OpenRun{{RunID: runID, Generation: 1, AckedGeneration: 1, BoundJobUID: "job-1", DeadlineSlotMillis: 10000}},
		outcomes: []string{cellapi.OutcomeRunAhead, cellapi.OutcomeRunAhead, cellapi.OutcomeRunStale, cellapi.OutcomeAccepted},
	}
	a := newAgent(t, c, g)
	pod := func() *corev1.Pod {
		p := &corev1.Pod{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(objs[2]), p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for i := range 3 {
		round(t, a)
		if !slices.Contains(pod().Finalizers, loopruntimev1.RunPodFinalizer) {
			t.Fatalf("round %d let go of the pod on a report the API did not take", i)
		}
	}
	round(t, a)
	if slices.Contains(pod().Finalizers, loopruntimev1.RunPodFinalizer) {
		t.Fatal("the accepted report did not let go of the pod")
	}
	ids := map[string]bool{}
	for _, r := range g.reports[:4] {
		ids[r.ReportID] = true
		if r.Generation != 1 || r.StampSlot != 12 || r.WorkflowRunUID != "wr-1" || r.PersistedJobUID != "job-1" || r.JobAtName != "job-1" ||
			len(r.Pods) != 1 || r.Pods[0] != (cellapi.RunPod{UID: "pod-1", JobUID: "job-1", Outcome: cellapi.PodOutcomeSucceeded}) {
			t.Fatalf("reported %+v", r)
		}
	}
	if len(ids) != 4 {
		t.Fatalf("%d report IDs over 4 reports, want a new one each", len(ids))
	}
}

// A run the API has not seen acknowledged is not reported: the due loop acknowledges first.
func TestARunIsReportedOnlyAfterAnAcknowledgement(t *testing.T) {
	c := newCluster(t, interceptor.Funcs{}, running(t, nil)...)
	g := &gateway{open: []cellapi.OpenRun{{RunID: runID, Generation: 1}}, outcomes: []string{cellapi.OutcomeAccepted}}
	round(t, newAgent(t, c, g))
	if len(g.reports) != 0 {
		t.Fatalf("reported %+v before any acknowledgement", g.reports)
	}
}

// LossRereadsStatus: the bound Job is gone and the first read of the WorkflowRun holds no
// condition; the condition is lost only if the status read again still holds none.
func TestTheLossIsReportedOnlyAfterTheStatusIsReadAgain(t *testing.T) {
	gone := func(_ *loopruntimev1.WorkflowRun, job *batchv1.Job, _ *corev1.Pod) { job.Name = "elsewhere" }
	for _, copied := range []bool{false, true} {
		lists := 0
		funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if runs, ok := list.(*loopruntimev1.WorkflowRunList); ok && copied && len(runs.Items) == 1 {
				// The operator copies the condition between the agent's two reads.
				if lists++; lists >= 2 {
					runs.Items[0].Status.JobCondition = &loopruntimev1.WorkflowRunJobCondition{Type: loopruntimev1.JobTerminalFailed, JobUID: "job-1"}
				}
			}
			return nil
		}}
		c := newCluster(t, funcs, running(t, gone)...)
		g := &gateway{open: []cellapi.OpenRun{{RunID: runID, Generation: 2, AckedGeneration: 2, BoundJobUID: "job-1"}}, outcomes: []string{cellapi.OutcomeRunStale}}
		round(t, newAgent(t, c, g))
		if r := g.reports[0]; r.JobAtName != "" || r.ConditionLost == copied {
			t.Fatalf("with the condition copied %v, reported %+v", copied, r)
		}
	}
}

// A pod whose node is gone before its kubelet reported a final phase is lost; a pod still
// running is not reported.
func TestAPodOnANodeThatWentIsReportedLost(t *testing.T) {
	for nodeName, want := range map[string]int{"node-gone": 1, node: 0} {
		c := newCluster(t, interceptor.Funcs{}, running(t, func(_ *loopruntimev1.WorkflowRun, _ *batchv1.Job, pod *corev1.Pod) {
			pod.Spec.NodeName, pod.Status.Phase = nodeName, corev1.PodRunning
		})...)
		g := &gateway{open: []cellapi.OpenRun{{RunID: runID, Generation: 1, AckedGeneration: 1, BoundJobUID: "job-1"}}, outcomes: []string{cellapi.OutcomeAccepted}}
		round(t, newAgent(t, c, g))
		if pods := g.reports[0].Pods; len(pods) != want || want == 1 && pods[0].Outcome != cellapi.PodOutcomeLost {
			t.Fatalf("a running pod on %s reported %+v", nodeName, pods)
		}
	}
}

// CollectKeepsCond: the Job's condition finalizer goes only once the Job is being deleted,
// has no pod left, and the API accepted its condition or it never reached one.
func TestTheJobIsLetGoOnlyOnceTheAPIHoldsItsCondition(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    func(*loopruntimev1.WorkflowRun, *batchv1.Job, *corev1.Pod)
		outcome string
		letGo   bool
	}{
		"a Job not deleted": {edit: func(_ *loopruntimev1.WorkflowRun, _ *batchv1.Job, pod *corev1.Pod) { pod.Name = "gone" }, outcome: cellapi.OutcomeAccepted},
		"a condition the API did not take": {edit: func(wr *loopruntimev1.WorkflowRun, job *batchv1.Job, pod *corev1.Pod) {
			job.DeletionTimestamp, pod.Name = &metav1.Time{Time: time.Now()}, "gone"
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			wr.Status.JobCondition = &loopruntimev1.WorkflowRunJobCondition{Type: loopruntimev1.JobTerminalFailed, JobUID: "job-1"}
		}, outcome: cellapi.OutcomeRunAhead},
		"a condition not copied yet": {edit: func(_ *loopruntimev1.WorkflowRun, job *batchv1.Job, pod *corev1.Pod) {
			job.DeletionTimestamp, pod.Name = &metav1.Time{Time: time.Now()}, "gone"
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}, outcome: cellapi.OutcomeAccepted},
		"a pod still there": {edit: func(_ *loopruntimev1.WorkflowRun, job *batchv1.Job, _ *corev1.Pod) {
			job.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}, outcome: cellapi.OutcomeAccepted},
		"a condition the API accepted": {edit: func(wr *loopruntimev1.WorkflowRun, job *batchv1.Job, pod *corev1.Pod) {
			job.DeletionTimestamp, pod.Name = &metav1.Time{Time: time.Now()}, "gone"
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			wr.Status.JobCondition = &loopruntimev1.WorkflowRunJobCondition{Type: loopruntimev1.JobTerminalFailed, JobUID: "job-1"}
		}, outcome: cellapi.OutcomeAccepted, letGo: true},
		"a Job that never reached a condition": {edit: func(_ *loopruntimev1.WorkflowRun, job *batchv1.Job, pod *corev1.Pod) {
			job.DeletionTimestamp, pod.Name = &metav1.Time{Time: time.Now()}, "gone"
		}, outcome: cellapi.OutcomeAccepted, letGo: true},
	} {
		t.Run(name, func(t *testing.T) {
			objs := running(t, tc.edit)
			if objs[2].GetName() == "gone" {
				objs = objs[:2]
			}
			c := newCluster(t, interceptor.Funcs{}, objs...)
			g := &gateway{open: []cellapi.OpenRun{{RunID: runID, Generation: 2, AckedGeneration: 2, BoundJobUID: "job-1"}}, outcomes: []string{tc.outcome}}
			round(t, newAgent(t, c, g))
			job := &batchv1.Job{}
			err := c.Get(context.Background(), client.ObjectKeyFromObject(objs[1]), job)
			let := apierrors.IsNotFound(err) || err == nil && !slices.Contains(job.Finalizers, loopruntimev1.RunJobFinalizer)
			if let != tc.letGo {
				t.Fatalf("let go of the Job: %v (%v), want %v", let, err, tc.letGo)
			}
		})
	}
}

// A run that left the open list has its reservation released, which is final: the agent
// collects what holds its Job and pods, deletes the WorkflowRun and lets it go.
func TestARunReleasedByTheAPIIsCollected(t *testing.T) {
	c := newCluster(t, interceptor.Funcs{}, running(t, nil)...)
	a := newAgent(t, c, &gateway{})
	round(t, a)
	if wr := workflowRun(t, c); wr != nil && wr.DeletionTimestamp == nil {
		t.Fatal("a released run's WorkflowRun was not deleted")
	}
	round(t, a)
	if wr := workflowRun(t, c); wr != nil {
		t.Fatalf("the released run's WorkflowRun stays with finalizers %v", wr.Finalizers)
	}
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods); err != nil {
		t.Fatal(err)
	}
	for _, p := range pods.Items {
		if slices.Contains(p.Finalizers, loopruntimev1.RunPodFinalizer) {
			t.Fatalf("pod %s still holds the outcome finalizer", p.Name)
		}
	}

	open := newCluster(t, interceptor.Funcs{}, running(t, nil)...)
	round(t, newAgent(t, open, &gateway{open: []cellapi.OpenRun{{RunID: runID, Generation: 1}}}))
	if wr := workflowRun(t, open); wr == nil || wr.DeletionTimestamp != nil {
		t.Fatal("an open run's WorkflowRun was deleted")
	}
}
