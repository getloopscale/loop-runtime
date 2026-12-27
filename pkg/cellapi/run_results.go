// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

// The routes of the results service of workflow runs. The cell's run gate authenticated the
// pod and calls them for it, naming the pod in the headers below; the gateway checks that the
// run is one of the cell of the certificate. The bodies are the output's or the input's
// bytes, not JSON: the routes stream them, and MaxRequestBytesOf does not bound them.
const (
	// RouteRunOutput takes the output of a producer pod. The body is the file; the headers
	// carry its length and HeaderOutputDigest. The answer is a RunOutputRecorded, 201 when
	// this request took the pod's key and 200 when the key already held the same output.
	RouteRunOutput = "PUT /v1/cell/runs/{id}/output"
	// RouteRunInput returns the input of a run of a later stage: the previous stage's
	// winning output, with its length and HeaderInputDigest.
	RouteRunInput = "GET /v1/cell/runs/{id}/input"
)

// The headers of the run results routes.
const (
	// HeaderRunID, HeaderJobUID and HeaderPodUID name the pod the run gate authenticated:
	// the run in the path, the Job that owns the pod, and the pod's UID.
	HeaderRunID  = "X-Loopscale-Run-ID"
	HeaderJobUID = "X-Loopscale-Job-UID"
	HeaderPodUID = "X-Loopscale-Pod-UID"
	// HeaderOutputDigest is sha256:<hex> of the output the request carries.
	HeaderOutputDigest = "X-Loopscale-Output-Digest"
	// HeaderInputDigest is sha256:<hex> of the input the answer carries.
	HeaderInputDigest = "X-Loopscale-Input-Digest"
)

// The codes of the run results routes, beyond the common ones. The run entry acts on them:
//
//   - run_not_found: the run is not one of the cell's; nothing was written.
//   - output_refused: the run takes no output from this pod (not admitted, its outcome
//     known, the run not running or awaiting its output), or its key is sealed. For good.
//   - output_conflict: the pod's key holds another output, which stays. For good.
//   - output_too_large: the output is over the service's limit. For good.
//   - output_mismatch: the bytes that arrived do not match the declared length or digest;
//     nothing was written, and sending the same file again can succeed.
//   - no_input: the run is of a first stage and reads no input.
const (
	CodeRunNotFound    = "run_not_found"
	CodeOutputRefused  = "output_refused"
	CodeOutputConflict = "output_conflict"
	CodeOutputTooLarge = "output_too_large"
	CodeOutputMismatch = "output_mismatch"
	CodeNoInput        = "no_input"
)

// RunOutputRecorded is the output the run recorded for the pod.
type RunOutputRecorded struct {
	OutputID      string `json:"output_id"`
	ObjectVersion string `json:"object_version"`
	SizeBytes     int64  `json:"size_bytes"`
	// Digest is sha256:<hex> of what the store holds.
	Digest string `json:"digest"`
}
