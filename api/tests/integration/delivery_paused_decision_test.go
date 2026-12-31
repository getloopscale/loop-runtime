// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The decision on a paused revision (migration delivery_paused_revision): a revision whose
// snapshot pauses its workloads is certified on its components reported Paused, and every
// other revision on its components reported Ready, by the activation and by the progress
// deadline alike.

// scaledSnapshotOf is snapshotOf with one canonical ScaledObject per component, paused at
// zero when paused is set. A running snapshot still carries the ScaledObjects, with another
// annotation, so only the pause annotation tells the two apart.
func scaledSnapshotOf(content string, paused bool, components ...string) []byte {
	var base map[string]any
	if err := json.Unmarshal(snapshotOf(content, components...), &base); err != nil {
		panic(err)
	}
	objects := []any{}
	for _, c := range components {
		annotations := map[string]any{"autoscaling.keda.sh/polling-interval": "30"}
		if paused {
			annotations[cellapi.PausedReplicasAnnotation] = cellapi.PausedReplicas
		}
		objects = append(objects, map[string]any{"root": c, "manifest": map[string]any{
			"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
			"metadata": map[string]any{"name": c + "-scaledobject", "annotations": annotations},
		}})
	}
	base["objects"] = objects
	b, err := json.Marshal(base)
	if err != nil {
		panic(err)
	}
	return b
}

// deployedScaled is deployed with scaledSnapshotOf.
func (f decisionFixture) deployedScaled(t *testing.T, name string, paused bool, components ...string) (ports.DeliveryEnvironment, string, int64) {
	t.Helper()
	env := f.environment(t, doutTenant, name, "cell-0")
	op := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, op, name)
	in.Snapshot = scaledSnapshotOf(name, paused, components...)
	rev := f.beginOp(t, in)
	f.acknowledged(t, env, "uid-1")
	return env, op, rev.Revision
}

func TestTheDecisionJudgesEachRevisionAgainstTheStateItWants(t *testing.T) {
	paused, ready := cellapi.ComponentStatePaused, "Ready"
	for name, tc := range map[string]struct {
		paused bool
		web    string
		worker string
		want   ports.DeliveryDecisionOutcome
	}{
		"a paused revision with every component Paused":  {true, paused, paused, ports.DeliveryDecisionActivated},
		"a paused revision with a component still Ready": {true, paused, ready, ports.DeliveryDecisionNegative},
		"a paused revision with every component Ready":   {true, ready, ready, ports.DeliveryDecisionNegative},
		"a running revision with a component Paused":     {false, ready, paused, ports.DeliveryDecisionNegative},
		"a running revision with every component Ready":  {false, ready, ready, ports.DeliveryDecisionActivated},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, op, rev := f.deployedScaled(t, "dec-paused", tc.paused, "web", "worker")
			s := uuid.NewString()
			f.observe(t, "cell-0", s, 1)
			r := f.request(t, env)
			f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", tc.web), component(env, rev, "worker", tc.worker))
			f.wantDecision(t, env, r, tc.want)
			if tc.want == ports.DeliveryDecisionActivated {
				f.ended(t, env, op, "succeeded", 1)
			} else {
				f.ended(t, env, op, "in_flight", 0)
			}
		})
	}
}

func TestTheProgressDeadlineJudgesAPausedRevisionOnItsComponentsPaused(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		want  ports.DeliveryDecisionOutcome
	}{
		"every component Paused":  {cellapi.ComponentStatePaused, ports.DeliveryDecisionReady},
		"a component still Ready": {"Ready", ports.DeliveryDecisionFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, op, rev := f.deployedScaled(t, "dl-paused", true, "web")
			s := uuid.NewString()
			f.spent(t, env, rev, s)
			f.observe(t, env.CellID, s, 3)
			f.statusIn(t, env, "uid-1", s, 3, true, component(env, rev, "web", tc.state))
			if d := f.fail(t, env, op); d.Outcome != tc.want {
				t.Fatalf("progress deadline of a paused revision with %s = %+v, want %s", name, d, tc.want)
			}
		})
	}
}
