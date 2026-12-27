// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package rungate is the wire between a run's pod and the cell's run gate: the start gate
// of a workflow run (formal/runs/WorkflowRun.tla, Admit). The pod's wrapper asks the gate to
// admit the pod before the program starts; the gate learns the pod from the pod's projected
// ServiceAccount token, never from the request, and asks the API.
package rungate

// Audience is the audience of the token a run's pod authenticates to the gate with.
const Audience = "loopscale-run-gate"

// RouteAdmit is the gate's admission of the calling pod into its run.
const RouteAdmit = "POST /v1/runs/{id}/admit"

// AdmitPath is the path of RouteAdmit for a run.
func AdmitPath(runID string) string { return "/v1/runs/" + runID + "/admit" }

// Admission is the gate's answer: whether the API admitted the pod. A pod not admitted
// never runs its program: another pod of the run was admitted first, or the run was
// stopped.
type Admission struct {
	Admitted bool `json:"admitted"`
}

// ExitNotAdmitted is the wrapper's exit code when the gate refuses the pod (EX_TEMPFAIL):
// the program never ran.
const ExitNotAdmitted = 75
