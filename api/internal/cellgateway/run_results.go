// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/runresults"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Results is what the gateway asks of the results service of workflow runs.
type Results interface {
	Put(ctx context.Context, p runresults.Producer, up runresults.Upload) (runresults.Recorded, error)
	Input(ctx context.Context, p runresults.Producer) (runresults.Input, error)
}

// resultsTransferTimeout bounds the reading of an output or the writing of an input, past
// the server's own 30 seconds: an output of the service's limit takes longer on a slow
// link between the cell and the core.
const resultsTransferTimeout = 5 * time.Minute

func (cfg Config) producer(w http.ResponseWriter, r *http.Request) (runresults.Producer, bool) {
	id, _ := IdentityFrom(r.Context())
	p := runresults.Producer{
		CellID: id.CellID, RunID: r.PathValue("id"),
		JobUID: r.Header.Get(cellapi.HeaderJobUID), PodUID: r.Header.Get(cellapi.HeaderPodUID),
	}
	if h := r.Header.Get(cellapi.HeaderRunID); h != p.RunID || p.JobUID == "" || p.PodUID == "" {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest,
			"the run gate names the run of the path, the pod's Job and the pod in "+cellapi.HeaderRunID+", "+
				cellapi.HeaderJobUID+" and "+cellapi.HeaderPodUID)
		return runresults.Producer{}, false
	}
	return p, true
}

func extendDeadlines(w http.ResponseWriter, now time.Time) {
	rc := http.NewResponseController(w)
	// A writer that does not support deadlines keeps the server's; the transfer may then
	// end at 30 seconds, and the run entry sends again.
	_ = rc.SetReadDeadline(now.Add(resultsTransferTimeout))
	_ = rc.SetWriteDeadline(now.Add(resultsTransferTimeout))
}

// runOutput takes a producer's output, streamed, and answers what the run recorded.
func (cfg Config) runOutput(w http.ResponseWriter, r *http.Request) {
	p, ok := cfg.producer(w, r)
	if !ok {
		return
	}
	if r.ContentLength < 0 {
		cfg.writeError(w, http.StatusLengthRequired, cellapi.CodeInvalidRequest, "an output needs its Content-Length")
		return
	}
	extendDeadlines(w, cfg.Now())
	got, err := cfg.Results.Put(r.Context(), p, runresults.Upload{
		Body: r.Body, DeclaredSize: r.ContentLength, DeclaredDigest: r.Header.Get(cellapi.HeaderOutputDigest),
	})
	if err != nil {
		cfg.resultsError(w, p, "output", err)
		return
	}
	status := http.StatusOK
	if got.Created {
		status = http.StatusCreated
	}
	cfg.writeJSON(w, status, cellapi.RunOutputRecorded{
		OutputID: got.OutputID, ObjectVersion: got.ObjectVersion, SizeBytes: got.SizeBytes, Digest: "sha256:" + got.Digest,
	})
}

// runInput streams the input of a run of a later stage.
func (cfg Config) runInput(w http.ResponseWriter, r *http.Request) {
	p, ok := cfg.producer(w, r)
	if !ok {
		return
	}
	in, err := cfg.Results.Input(r.Context(), p)
	if err != nil {
		cfg.resultsError(w, p, "input", err)
		return
	}
	defer func() { _ = in.Body.Close() }()
	extendDeadlines(w, cfg.Now())
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(in.SizeBytes, 10))
	w.Header().Set(cellapi.HeaderInputDigest, "sha256:"+in.Digest)
	w.WriteHeader(http.StatusOK)
	if n, err := io.Copy(w, in.Body); err != nil || n != in.SizeBytes {
		// The status is sent; the run entry checks the length and the digest and asks
		// again.
		cfg.Logger.Warn("cell gateway: stream a run input", "run_id", p.RunID, "bytes", n, "error", err)
	}
}

func (cfg Config) resultsError(w http.ResponseWriter, p runresults.Producer, what string, err error) {
	switch {
	case errors.Is(err, ports.ErrRunNotFound):
		cfg.writeError(w, http.StatusNotFound, cellapi.CodeRunNotFound, "run "+p.RunID+" is not one of the cell's")
	case errors.Is(err, ports.ErrRunInvalidRequest):
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, err.Error())
	case errors.Is(err, runresults.ErrGrantRefused), errors.Is(err, runresults.ErrKeySealed),
		errors.Is(err, ports.ErrRunTransitionNotAllowed):
		cfg.writeError(w, http.StatusForbidden, cellapi.CodeOutputRefused, err.Error())
	case errors.Is(err, ports.ErrRunIntegrity):
		cfg.writeError(w, http.StatusConflict, cellapi.CodeOutputConflict, err.Error())
	case errors.Is(err, runresults.ErrOutputTooLarge):
		cfg.writeError(w, http.StatusRequestEntityTooLarge, cellapi.CodeOutputTooLarge, err.Error())
	case errors.Is(err, runresults.ErrOutputMismatch):
		cfg.writeError(w, http.StatusUnprocessableEntity, cellapi.CodeOutputMismatch, err.Error())
	case errors.Is(err, runresults.ErrNoInput):
		cfg.writeError(w, http.StatusNotFound, cellapi.CodeNoInput, "run "+p.RunID+" reads no input")
	default:
		cfg.Logger.Error("cell gateway: run "+what, "run_id", p.RunID, "pod_uid", p.PodUID, "error", err)
		w.Header().Set("Retry-After", "5")
		cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the results service is unavailable")
	}
}
