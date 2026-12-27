// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package runresults is the results service of workflow runs (phase 6.1 of #1062, #1301;
// formal/runs/WorkflowRun.tla). It is the only writer of the outputs bucket: a producer pod
// never reaches the store, it hands its output to the cell's run gate, which hands it here
// with the pod's identity.
//
// The protocol, step by step as the model names it:
//
//   - Grant. The service records the upload intent (workflow_run_grant_upload) before it
//     writes anything for the pod.
//   - The PUT. The service creates the attempt's own key with If-None-Match: *, so a key, once
//     taken, is never replaced by a producer.
//   - RecordOutput. The service reads the key back, hashes the version it holds, and records
//     what it read. A lost answer is recovered by reading the key again.
//   - Seal, in three steps that may stop between any two: the service asks whether it may
//     (workflow_run_may_seal), creates its own seal object at the empty key with
//     If-None-Match: *, reads the key back and records the seal, or the producer's output if
//     that create lost.
//   - Collection. After the run's terminal a losing output is marked collected, its key gets
//     a tombstone under If-Match of the exact object it replaces, the losing version is
//     removed by its ID, and the tombstone is recorded. The key never empties.
//
// Premises of the bucket, checked by every probe: versioning enabled. The other premises,
// that versioning is never suspended, that no key of the prefix is deleted without a version
// and that no lifecycle rule expires current versions there, belong to the bucket's policy.
package runresults

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The user metadata the service writes on every object of the bucket, and reads back.
const (
	metaKind           = "loopscale-kind"
	metaDeclaredDigest = "loopscale-declared-digest"
	metaDeclaredSize   = "loopscale-declared-size"

	kindOutput    = "output"
	kindSeal      = "seal"
	kindTombstone = "tombstone"
)

var (
	// ErrGrantRefused is an upload the run does not take: the run is not Running or
	// AwaitingOutput, or the pod is not admitted with its outcome still open.
	ErrGrantRefused = errors.New("runresults: the run does not take an output from this pod")
	// ErrKeySealed is an upload that came after the service sealed the pod's key.
	ErrKeySealed = errors.New("runresults: the pod's key is sealed")
	// ErrOutputTooLarge is an output over the service's limit.
	ErrOutputTooLarge = errors.New("runresults: the output is over the size limit")
	// ErrOutputMismatch is an upload whose bytes do not match the size or the digest it
	// declared: nothing was written, and sending the same file again can succeed.
	ErrOutputMismatch = errors.New("runresults: the output does not match what was declared")
	// ErrNoInput is an input request of a first stage, which reads none.
	ErrNoInput = errors.New("runresults: the run reads no input")
	// ErrStoreUnavailable is a store that did not answer, or a concurrent write whose result
	// is not known yet: the same request can succeed later.
	ErrStoreUnavailable = errors.New("runresults: the object store did not answer")
)

// Runs is what the service asks of the run store.
type Runs interface {
	GetAcrossTenants(ctx context.Context, runID string) (ports.WorkflowRun, error)
	GrantUpload(ctx context.Context, runID, jobUID, podUID string) (bool, error)
	RecordOutput(ctx context.Context, o ports.RunOutput) (string, error)
	MaySeal(ctx context.Context, runID, podUID string) (bool, error)
	Seal(ctx context.Context, runID, podUID string) error
	CollectOutput(ctx context.Context, outputID string) (bool, error)
	Probe(ctx context.Context) error
	OpenIntents(ctx context.Context, batch int) ([]ports.RunIntent, error)
	OutputsToCollect(ctx context.Context, batch int) ([]ports.RunOutputToCollect, error)
	Output(ctx context.Context, outputID string) (ports.RecordedRunOutput, error)
	Tombstoned(ctx context.Context, outputID string) error
}

// Objects is what the service asks of the outputs bucket.
type Objects interface {
	CreateIfAbsent(ctx context.Context, bucket, key string, body io.Reader, size int64, meta map[string]string) (string, error)
	ReplaceIfMatch(ctx context.Context, bucket, key, etag string, body io.Reader, size int64, meta map[string]string) (string, error)
	Head(ctx context.Context, bucket, key string) (objectstore.ObjectHead, error)
	HeadVersion(ctx context.Context, bucket, key, versionID string) (objectstore.ObjectHead, error)
	OpenVersion(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, error)
	RemoveVersion(ctx context.Context, bucket, key, versionID string) error
	VersioningEnabled(ctx context.Context, bucket string) (bool, error)
}

// Producer is the pod that sends an output or asks for an input, as the cell's run gate
// authenticated it, and the cell the request came from.
type Producer struct {
	CellID string
	RunID  string
	JobUID string
	PodUID string
}

// Upload is what a producer declares of the output it sends.
type Upload struct {
	Body           io.Reader
	DeclaredSize   int64
	DeclaredDigest string
}

// Recorded is an output the run recorded.
type Recorded struct {
	OutputID      string
	ObjectVersion string
	SizeBytes     int64
	Digest        string
	// Created is true when this request's create took the key; false when the key already
	// held the same output.
	Created bool
}

// Service is the results service.
type Service struct {
	Runs    Runs
	Objects Objects
	Bucket  string
	// MaxOutputBytes bounds an output.
	MaxOutputBytes int64
	// SpoolDir holds an upload while it is hashed, before it is written; empty is the
	// system's temporary directory.
	SpoolDir string
	Logger   *slog.Logger
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseDigest takes "sha256:<hex>" and returns the hex.
func ParseDigest(s string) (string, error) {
	hexPart, ok := strings.CutPrefix(s, "sha256:")
	if !ok || !hexDigest.MatchString(hexPart) {
		return "", fmt.Errorf("a digest is sha256:<64 lower-case hex digits>, got %q", s)
	}
	return hexPart, nil
}

// OutputKey is the key of the attempt of pod podUID of run runID.
func OutputKey(tenantID, runID, podUID string) string {
	return "runs/" + tenantID + "/" + runID + "/" + podUID + "/output"
}

func (s *Service) runInCell(ctx context.Context, p Producer) (ports.WorkflowRun, error) {
	if p.CellID == "" || p.RunID == "" || p.JobUID == "" || p.PodUID == "" {
		return ports.WorkflowRun{}, fmt.Errorf("runresults: a producer needs a cell, a run, a Job and a pod: %w", ports.ErrRunInvalidRequest)
	}
	run, err := s.Runs.GetAcrossTenants(ctx, p.RunID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if run.CellID != p.CellID {
		// A run of another cell is reported as absent, not as forbidden: the cell learns
		// nothing about runs it does not hold.
		return ports.WorkflowRun{}, fmt.Errorf("run %s in cell %s: %w", p.RunID, p.CellID, ports.ErrRunNotFound)
	}
	return run, nil
}

// Put takes the output of producer p: it hashes the bytes, records the intent, creates the
// pod's key, reads it back and records what it holds. Sending the same output again returns
// the same record.
func (s *Service) Put(ctx context.Context, p Producer, up Upload) (Recorded, error) {
	run, err := s.runInCell(ctx, p)
	if err != nil {
		return Recorded{}, err
	}
	declared, err := ParseDigest(up.DeclaredDigest)
	if err != nil {
		return Recorded{}, fmt.Errorf("%w: %w", ports.ErrRunInvalidRequest, err)
	}
	if up.DeclaredSize < 0 {
		return Recorded{}, fmt.Errorf("runresults: declared size %d: %w", up.DeclaredSize, ports.ErrRunInvalidRequest)
	}
	if up.DeclaredSize > s.MaxOutputBytes {
		return Recorded{}, fmt.Errorf("runresults: %d bytes, limit %d: %w", up.DeclaredSize, s.MaxOutputBytes, ErrOutputTooLarge)
	}
	spool, err := s.spool(up.Body, up.DeclaredSize, declared)
	if err != nil {
		return Recorded{}, err
	}
	defer func() { _ = spool.Close(); _ = os.Remove(spool.Name()) }()

	key := OutputKey(run.TenantID, p.RunID, p.PodUID)
	granted, err := s.Runs.GrantUpload(ctx, p.RunID, p.JobUID, p.PodUID)
	if err != nil {
		return Recorded{}, err
	}
	created := false
	if granted {
		meta := map[string]string{
			metaKind: kindOutput, metaDeclaredDigest: declared, metaDeclaredSize: strconv.FormatInt(up.DeclaredSize, 10),
		}
		_, err = s.Objects.CreateIfAbsent(ctx, s.Bucket, key, spool, up.DeclaredSize, meta)
		switch {
		case err == nil:
			created = true
		case errors.Is(err, objectstore.ErrKeyTaken), errors.Is(err, objectstore.ErrConditionalConflict):
			// The key holds something already, or a write of it was in flight: what it
			// holds decides.
		default:
			return Recorded{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
	}
	// A grant refused may still be the same output sent again after its intent was recorded:
	// the key tells.
	rec, err := s.readBack(ctx, ports.RunIntent{RunID: p.RunID, TenantID: run.TenantID, JobUID: p.JobUID, PodUID: p.PodUID})
	switch {
	case errors.Is(err, objectstore.ErrNoObject):
		if !granted {
			return Recorded{}, ErrGrantRefused
		}
		// The create answered and the key is empty, or a concurrent write was in flight.
		return Recorded{}, fmt.Errorf("%w: the key of pod %s is empty after its create", ErrStoreUnavailable, p.PodUID)
	case err != nil:
		return Recorded{}, err
	}
	if rec.Digest != declared || rec.SizeBytes != up.DeclaredSize {
		// The key holds another output of the same pod: the first one stays.
		return Recorded{}, fmt.Errorf("pod %s of run %s already holds another output: %w", p.PodUID, p.RunID, ports.ErrRunIntegrity)
	}
	rec.Created = created
	return rec, nil
}

// spool copies body to a temporary file, at most size bytes and one more, and checks it
// against what was declared. The file is positioned at its start.
func (s *Service) spool(body io.Reader, size int64, digest string) (*os.File, error) {
	f, err := os.CreateTemp(s.SpoolDir, "run-output-*")
	if err != nil {
		return nil, fmt.Errorf("runresults: spool: %w", err)
	}
	fail := func(err error) (*os.File, error) {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, size+1))
	if err != nil {
		return fail(fmt.Errorf("runresults: read the upload: %w", err))
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return fail(fmt.Errorf("%w: %d bytes, sha256:%s", ErrOutputMismatch, n, hex.EncodeToString(h.Sum(nil))))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(fmt.Errorf("runresults: spool: %w", err))
	}
	return f, nil
}

// readBack reads what the key of intent in holds and records it: the producer's output is
// recorded, the service's seal is marked. ErrNoObject when the key is empty.
func (s *Service) readBack(ctx context.Context, in ports.RunIntent) (Recorded, error) {
	key := OutputKey(in.TenantID, in.RunID, in.PodUID)
	head, err := s.Objects.Head(ctx, s.Bucket, key)
	if errors.Is(err, objectstore.ErrNoObject) {
		return Recorded{}, err
	}
	if err != nil {
		return Recorded{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	switch head.Metadata[metaKind] {
	case kindSeal:
		if err := s.Runs.Seal(ctx, in.RunID, in.PodUID); err != nil {
			return Recorded{}, err
		}
		return Recorded{}, ErrKeySealed
	case kindOutput:
	default:
		// A tombstone, or an object the service never writes, at a key with an open intent.
		return Recorded{}, fmt.Errorf("the key of pod %s of run %s holds a %q object: %w", in.PodUID, in.RunID, head.Metadata[metaKind], ports.ErrRunIntegrity)
	}
	declaredSize, err := strconv.ParseInt(head.Metadata[metaDeclaredSize], 10, 64)
	if err != nil || !hexDigest.MatchString(head.Metadata[metaDeclaredDigest]) {
		return Recorded{}, fmt.Errorf("the output of pod %s of run %s carries no declaration: %w", in.PodUID, in.RunID, ports.ErrRunIntegrity)
	}
	size, digest, err := s.hashVersion(ctx, key, head.VersionID)
	if err != nil {
		return Recorded{}, err
	}
	id, err := s.Runs.RecordOutput(ctx, ports.RunOutput{
		RunID: in.RunID, JobUID: in.JobUID, PodUID: in.PodUID, ObjectKey: key, ObjectVersion: head.VersionID,
		SizeBytes: size, Digest: digest, DeclaredSize: declaredSize, DeclaredDigest: head.Metadata[metaDeclaredDigest],
	})
	if err != nil {
		return Recorded{}, err
	}
	return Recorded{OutputID: id, ObjectVersion: head.VersionID, SizeBytes: size, Digest: digest}, nil
}

func (s *Service) hashVersion(ctx context.Context, key, version string) (int64, string, error) {
	body, err := s.Objects.OpenVersion(ctx, s.Bucket, key, version)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	defer func() { _ = body.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, body)
	if err != nil {
		return 0, "", fmt.Errorf("%w: read %s version %s: %w", ErrStoreUnavailable, key, version, err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// Input is the previous stage's winning output, for a pod of run p.RunID's bound Job.
type Input struct {
	Body      io.ReadCloser
	SizeBytes int64
	Digest    string
}

// Input opens the input of the producer's run: the winning output of the previous stage,
// at the version recorded. The caller closes Body.
func (s *Service) Input(ctx context.Context, p Producer) (Input, error) {
	run, err := s.runInCell(ctx, p)
	if err != nil {
		return Input{}, err
	}
	if run.InputOutputID == "" {
		return Input{}, ErrNoInput
	}
	if run.JobUID != p.JobUID || (run.State != ports.WorkflowRunRunning && run.State != ports.WorkflowRunAwaitingOutput) {
		return Input{}, ErrGrantRefused
	}
	in, err := s.Runs.Output(ctx, run.InputOutputID)
	if err != nil {
		return Input{}, err
	}
	body, err := s.Objects.OpenVersion(ctx, s.Bucket, in.ObjectKey, in.ObjectVersion)
	if err != nil {
		return Input{}, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	return Input{Body: body, SizeBytes: in.SizeBytes, Digest: in.Digest}, nil
}
