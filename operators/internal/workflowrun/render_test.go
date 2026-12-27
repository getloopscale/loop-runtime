// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package workflowrun_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/workflowrun"
)

const (
	runID      = "5f0c9e3a-7a7e-4d4b-9a51-0c4f7c1f0d11"
	appImage   = "registry.example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	entryImage = "registry.example/run-entry@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

var (
	identity = loopruntimev1.EnvironmentIdentity{TenantID: "tn-runs-a", ProjectID: "proj-shop-a", EnvironmentUID: "0c000000-0000-4000-8000-0000000000a1"}
	profile  = loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-run", PriorityClassName: "loop-runtime-tenant-pro"}
	config   = workflowrun.RenderConfig{
		EntryImage: entryImage, GateService: types.NamespacedName{Namespace: "loop-runtime-system", Name: "loop-runtime-run-gate"},
		GatePort: 8443, GateCAConfigMap: "run-gate-ca",
	}
	// gateIP is the run gate's ClusterIP; the envtest replaces it with the one its Service got.
	gateIP = "10.96.0.40"
)

// snapshot is the stage's executable snapshot as StartRun writes it, changed by edit.
func snapshot(edit func(map[string]any)) []byte {
	s := map[string]any{
		"version": 1, "component": "worker", "image": appImage, "command": []string{"sh", "-c", "python main.py"},
		"activeDeadlineSeconds": 600,
		"resources":             map[string]any{"cpuMillis": 500, "memoryBytes": 536870912, "ephemeralStorageBytes": 1073741824},
		"priorityClassName":     profile.PriorityClassName,
		"env":                   map[string]string{"MODE": "batch"},
		"secrets":               []map[string]string{{"name": "OPENAI_API_KEY", "secret": "app-env", "version": "3"}},
	}
	if edit != nil {
		edit(s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return b
}

// workflowRun is the WorkflowRun the agent writes for the run, over the snapshot.
func workflowRun(ns string, snap []byte) *loopruntimev1.WorkflowRun {
	sum := sha256.Sum256(snap)
	return &loopruntimev1.WorkflowRun{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.RunObjectName(runID), Namespace: ns, UID: "wr-uid-1"},
		Spec: loopruntimev1.WorkflowRunSpec{
			RunID: runID, WorkflowID: "9a1f0c3e-1111-4222-8333-444455556666", Stage: 1, Attempt: 1,
			Identity: identity, Component: "worker", ActiveDeadlineSeconds: 600,
			Snapshot: snap, SnapshotDigest: hex.EncodeToString(sum[:]),
		},
	}
}

func TestTheCellRefusesASnapshotItCannotRunAsTheAPIMeantIt(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(map[string]any)
		wr     func(*loopruntimev1.WorkflowRun)
		detail string
	}{
		"another version":                     {edit: func(s map[string]any) { s["version"] = 2 }, detail: "of version 2"},
		"an image by tag":                     {edit: func(s map[string]any) { s["image"] = "registry.example/app:latest" }, detail: "not named by digest"},
		"a field the cell does not know":      {edit: func(s map[string]any) { s["hostNetwork"] = true }, detail: "unknown field"},
		"another component":                   {edit: func(s map[string]any) { s["component"] = "web" }, detail: `component "web"`},
		"no command":                          {edit: func(s map[string]any) { s["command"] = []string{} }, detail: "no command"},
		"a deadline the command does not say": {edit: func(s map[string]any) { s["activeDeadlineSeconds"] = 601 }, detail: "the API's command says 600s"},
		"no disk":                             {edit: func(s map[string]any) { s["resources"] = map[string]any{"cpuMillis": 500, "memoryBytes": 1} }, detail: "not all positive"},
		"a platform variable":                 {edit: func(s map[string]any) { s["env"] = map[string]string{"LOOPSCALE_RUN_ID": "other"} }, detail: "reserves"},
		"a secret twice": {edit: func(s map[string]any) {
			s["secrets"] = []map[string]string{{"name": "KEY", "secret": "app-env", "version": "1"}, {"name": "KEY", "secret": "app-env", "version": "1"}}
		}, detail: "appears twice"},
		"a secret that is also a variable":    {edit: func(s map[string]any) { s["env"] = map[string]string{"OPENAI_API_KEY": "x"} }, detail: "both a variable and a secret"},
		"a snapshot that is not its digest's": {wr: func(wr *loopruntimev1.WorkflowRun) { wr.Spec.SnapshotDigest = strings.Repeat("0", 64) }, detail: "does not match its digest"},
	} {
		t.Run(name, func(t *testing.T) {
			wr := workflowRun("shop-production-a-run", snapshot(tc.edit))
			if tc.wr != nil {
				tc.wr(wr)
			}
			_, err := workflowrun.ParseSnapshot(wr)
			if !errors.Is(err, workflowrun.ErrSnapshotRefused) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("ParseSnapshot = %v, want a refusal that says %q", err, tc.detail)
			}
		})
	}
}

func TestTheRunsPodTakesTheProfileOfItsRunNamespace(t *testing.T) {
	wr := workflowRun("shop-production-a-run", snapshot(nil))
	snap, err := workflowrun.ParseSnapshot(wr)
	if err != nil {
		t.Fatal(err)
	}
	param := &loopruntimev1.CellEnvironment{Spec: loopruntimev1.CellEnvironmentSpec{Identity: identity, Role: loopruntimev1.NamespaceRoleRun, ExecutionProfile: profile}}
	if got, err := workflowrun.ProfileOf(wr, snap, param); err != nil || got != profile {
		t.Fatalf("ProfileOf = %+v, %v; want the namespace's profile", got, err)
	}
	app := param.DeepCopy()
	app.Spec.Role = loopruntimev1.NamespaceRoleApp
	if _, err := workflowrun.ProfileOf(wr, snap, app); !errors.Is(err, workflowrun.ErrNotARunNamespace) {
		t.Fatalf("ProfileOf in an App namespace = %v, want ErrNotARunNamespace", err)
	}
	other := param.DeepCopy()
	other.Spec.Identity.EnvironmentUID = "0c000000-0000-4000-8000-0000000000b2"
	if _, err := workflowrun.ProfileOf(wr, snap, other); !errors.Is(err, workflowrun.ErrNotARunNamespace) {
		t.Fatalf("ProfileOf in another environment's namespace = %v, want ErrNotARunNamespace", err)
	}
	lower := param.DeepCopy()
	lower.Spec.ExecutionProfile.PriorityClassName = "loop-runtime-tenant-free"
	if _, err := workflowrun.ProfileOf(wr, snap, lower); !errors.Is(err, workflowrun.ErrSnapshotRefused) {
		t.Fatalf("ProfileOf at another priority class = %v, want ErrSnapshotRefused", err)
	}
}

// The Job runs the program once, as the model's Job does: one pod, no retry, never
// restarted, suspended until the operator persisted it, owned by the WorkflowRun and held
// by the condition finalizer until the API holds its condition.
func TestTheRunsJobRunsItsProgramOnceUnderTheGate(t *testing.T) {
	wr := workflowRun("shop-production-a-run", snapshot(nil))
	snap, err := workflowrun.ParseSnapshot(wr)
	if err != nil {
		t.Fatal(err)
	}
	job := workflowrun.RenderJob(wr, snap, profile, config, gateIP)

	if job.Name != "run-"+runID || job.Namespace != wr.Namespace {
		t.Fatalf("the Job is %s/%s, want it at the run's name in the run's namespace", job.Namespace, job.Name)
	}
	owner := metav1.GetControllerOf(job)
	if owner == nil || owner.UID != wr.UID || owner.Kind != "WorkflowRun" || owner.BlockOwnerDeletion == nil || !*owner.BlockOwnerDeletion {
		t.Fatalf("the Job's controller is %+v, want the WorkflowRun blocking its deletion", owner)
	}
	if len(job.Finalizers) != 1 || job.Finalizers[0] != loopruntimev1.RunJobFinalizer {
		t.Fatalf("the Job's finalizers are %v", job.Finalizers)
	}
	spec := job.Spec
	if !*spec.Suspend || *spec.Parallelism != 1 || *spec.Completions != 1 || *spec.BackoffLimit != 0 || *spec.ActiveDeadlineSeconds != 600 ||
		*spec.PodReplacementPolicy != batchv1.Failed {
		t.Fatalf("the Job's spec runs more than once or unbounded: %+v", spec)
	}
	pod := spec.Template.Spec
	if pod.RestartPolicy != corev1.RestartPolicyNever || pod.ServiceAccountName != profile.ServiceAccountName ||
		pod.PriorityClassName != profile.PriorityClassName || *pod.AutomountServiceAccountToken {
		t.Fatalf("the pod restarts, or runs outside the namespace's profile: %+v", pod)
	}
	if f := spec.Template.Finalizers; len(f) != 1 || f[0] != loopruntimev1.RunPodFinalizer {
		t.Fatalf("the pods' finalizers are %v, want the outcome finalizer", f)
	}
	for _, labels := range []map[string]string{job.Labels, spec.Template.Labels} {
		if labels[loopruntimev1.LabelRunID] != runID || labels["runtime.getloopscale.com/environment-uid"] != identity.EnvironmentUID {
			t.Fatalf("labels %v do not name the run and its environment", labels)
		}
	}
	main := pod.Containers[0]
	if main.Image != appImage || strings.Join(main.Command, " ") != workflowrun.EntryPath+" exec -- sh -c python main.py" {
		t.Fatalf("the program does not run under the gate's wrapper: %s %v", main.Image, main.Command)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range main.Env {
		env[e.Name] = e
	}
	if env["LOOPSCALE_RUN_ID"].Value != runID || env["LOOPSCALE_OUTPUT_PATH"].Value != workflowrun.OutputPath || env["MODE"].Value != "batch" {
		t.Fatalf("the program's environment is %v", main.Env)
	}
	if ref := env["OPENAI_API_KEY"].ValueFrom; ref == nil || ref.SecretKeyRef.Name != "app-env" || ref.SecretKeyRef.Key != "OPENAI_API_KEY" {
		t.Fatalf("the secret is not read from its Secret: %+v", env["OPENAI_API_KEY"])
	}
	if _, ok := env["LOOPSCALE_INPUT_PATH"]; ok {
		t.Fatal("stage 1 reads an input")
	}
	if a := pod.HostAliases; len(a) != 1 || a[0].IP != gateIP || len(a[0].Hostnames) != 1 || a[0].Hostnames[0] != "loop-runtime-run-gate.loop-runtime-system.svc" ||
		env["LOOPSCALE_RUN_GATE_URL"].Value != "https://loop-runtime-run-gate.loop-runtime-system.svc:8443" {
		t.Fatalf("the pod does not reach the gate by its name without DNS: %+v %s", a, env["LOOPSCALE_RUN_GATE_URL"].Value)
	}
	if pod.InitContainers[0].Image != entryImage {
		t.Fatalf("the wrapper comes from %s", pod.InitContainers[0].Image)
	}

	wr.Spec.Stage, wr.Spec.Input = 2, &loopruntimev1.WorkflowRunInput{ObjectKey: "k", ObjectVersion: "v", Digest: strings.Repeat("a", 64)}
	env = map[string]corev1.EnvVar{}
	for _, e := range workflowrun.RenderJob(wr, snap, profile, config, gateIP).Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e
	}
	if env["LOOPSCALE_INPUT_PATH"].Value != workflowrun.InputPath || env["LOOPSCALE_INPUT_DIGEST"].Value != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("stage 2 does not read its input: %v", env)
	}
}
