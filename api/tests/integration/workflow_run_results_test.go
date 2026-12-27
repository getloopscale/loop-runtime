// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/runresults"
)

// The results service of workflow runs (WorkflowRun.tla) against a real PostgreSQL and a
// real S3: the AWS emulator staging runs, at LOOP_RUNTIME_TEST_S3_ENDPOINT with the keys in
// LOOP_RUNTIME_TEST_S3_ACCESS_KEY and LOOP_RUNTIME_TEST_S3_SECRET_KEY. Each test gets a
// versioned bucket of its own. The store's conditional writes are the guards here: a test
// that passes with If-None-Match or If-Match taken out of the service does not hold them.

type resultsFixture struct {
	workflowRunFixture
	svc    *runresults.Service
	store  *objectstore.S3Store
	admin  *minio.Client
	bucket string
}

func newResultsFixture(t *testing.T) resultsFixture {
	t.Helper()
	f := newWorkflowRunFixture(t)
	endpoint := dsnOrSkip(t, "LOOP_RUNTIME_TEST_S3_ENDPOINT")
	access, secret := os.Getenv("LOOP_RUNTIME_TEST_S3_ACCESS_KEY"), os.Getenv("LOOP_RUNTIME_TEST_S3_SECRET_KEY")
	store, err := objectstore.NewS3Store(endpoint, access, secret)
	if err != nil {
		t.Fatalf("S3 store: %v", err)
	}
	host := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	admin, err := minio.New(host, &minio.Options{
		Creds: miniocreds.NewStaticV4(access, secret, ""), Secure: strings.HasPrefix(endpoint, "https://"),
		Region: "us-east-1", BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatalf("S3 admin client: %v", err)
	}
	bucket := "run-outputs-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	ctx := context.Background()
	if err := admin.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatalf("create bucket %s: %v", bucket, err)
	}
	if err := admin.EnableVersioning(ctx, bucket); err != nil {
		t.Fatalf("enable versioning of %s: %v", bucket, err)
	}
	return resultsFixture{
		workflowRunFixture: f, store: store, admin: admin, bucket: bucket,
		svc: &runresults.Service{
			Runs: f.cell, Objects: store, Bucket: bucket, MaxOutputBytes: 1 << 20, SpoolDir: t.TempDir(),
		},
	}
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func producer(runID, pod string) runresults.Producer {
	return runresults.Producer{CellID: wfrCell, RunID: runID, JobUID: wfrJob, PodUID: pod}
}

func uploadOf(content string) runresults.Upload {
	return runresults.Upload{
		Body: strings.NewReader(content), DeclaredSize: int64(len(content)), DeclaredDigest: "sha256:" + digestOf([]byte(content)),
	}
}

func (r resultsFixture) put(t *testing.T, runID, pod, content string) runresults.Recorded {
	t.Helper()
	got, err := r.svc.Put(context.Background(), producer(runID, pod), uploadOf(content))
	if err != nil {
		t.Fatalf("put the output of pod %s: %v", pod, err)
	}
	return got
}

func (r resultsFixture) head(t *testing.T, runID, pod string) (objectstore.ObjectHead, error) {
	t.Helper()
	return r.store.Head(context.Background(), r.bucket, runresults.OutputKey(wfrTenant, runID, pod))
}

// versions lists every version the bucket keeps of the pod's key, newest first.
func (r resultsFixture) versions(t *testing.T, runID, pod string) []minio.ObjectInfo {
	t.Helper()
	var out []minio.ObjectInfo
	key := runresults.OutputKey(wfrTenant, runID, pod)
	for o := range r.admin.ListObjects(context.Background(), r.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
		if o.Err != nil {
			t.Fatalf("list versions of %s: %v", key, o.Err)
		}
		if o.Key == key {
			out = append(out, o)
		}
	}
	return out
}

func (r resultsFixture) resolve(t *testing.T) int {
	t.Helper()
	n, err := r.svc.ResolveIntents(context.Background(), 100)
	if err != nil {
		t.Fatalf("resolve the open intents: %v", err)
	}
	return n
}

// The output a producer sends is the one the successor reads: the service records what it
// read back from the store, the run succeeds on it, and the second stage's pod gets the same
// bytes at the recorded version.
func TestResultsServicePassesTheRecordedOutputToTheNextStage(t *testing.T) {
	r := newResultsFixture(t)
	env, rev := r.environment(t, wfrTenant, "res-chain")
	started := r.start(t, startRequest(wfrTenant, env, rev, "res-chain", "plan", "act"))
	r.running(t, started.RunID, "pod-a")

	got := r.put(t, started.RunID, "pod-a", "the plan")
	if !got.Created || got.Digest != digestOf([]byte("the plan")) || got.SizeBytes != 8 || got.ObjectVersion == "" {
		t.Fatalf("the first put recorded %+v", got)
	}
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	runs := r.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 {
		t.Fatalf("the workflow has %d runs after the success, want 2", len(runs))
	}
	wantState(t, runs[0], ports.WorkflowRunSucceeded, "the first stage")
	if runs[0].WinnerOutputID != got.OutputID || runs[1].InputOutputID != got.OutputID {
		t.Fatalf("winner %s, successor input %s; want both %s", runs[0].WinnerOutputID, runs[1].InputOutputID, got.OutputID)
	}

	ctx := context.Background()
	if _, err := r.svc.Input(ctx, producer(started.RunID, "pod-a")); !errors.Is(err, runresults.ErrNoInput) {
		t.Fatalf("the first stage's input: %v, want ErrNoInput", err)
	}
	second := runs[1].RunID
	r.running(t, second, "pod-b")
	in, err := r.svc.Input(ctx, producer(second, "pod-b"))
	if err != nil {
		t.Fatalf("the second stage's input: %v", err)
	}
	defer func() { _ = in.Body.Close() }()
	body, err := io.ReadAll(in.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "the plan" || in.Digest != got.Digest || in.SizeBytes != got.SizeBytes {
		t.Fatalf("the second stage read %q (%s, %d), want the first stage's output", body, in.Digest, in.SizeBytes)
	}
	other := producer(second, "pod-b")
	other.CellID = "cell-1"
	if _, err := r.svc.Input(ctx, other); !errors.Is(err, ports.ErrRunNotFound) {
		t.Fatalf("the input asked from another cell: %v, want ErrRunNotFound", err)
	}
}

// An upload whose answer was lost is sent again: the service answers with the same output
// and version, and the key keeps one version. Another file for the same key is refused and
// the first stays (no replacement of a confirmed object).
func TestResendReturnsTheOriginalVersionAndAnotherFileIsRefused(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-resend")
	r.running(t, started.RunID, "pod-a")

	first := r.put(t, started.RunID, "pod-a", "result one")
	again := r.put(t, started.RunID, "pod-a", "result one")
	if again.Created || again.OutputID != first.OutputID || again.ObjectVersion != first.ObjectVersion {
		t.Fatalf("the resend recorded %+v, want the original %+v", again, first)
	}
	_, err := r.svc.Put(context.Background(), producer(started.RunID, "pod-a"), uploadOf("result two"))
	wantRunErr(t, err, ports.ErrRunIntegrity, "another output for the same pod")
	if v := r.versions(t, started.RunID, "pod-a"); len(v) != 1 || v[0].VersionID != first.ObjectVersion {
		t.Fatalf("the key holds %d versions, want only %s", len(v), first.ObjectVersion)
	}
}

// Bytes that do not match what the producer declared are never written: the key stays
// empty, and the same file sent intact is recorded.
func TestUploadThatDoesNotMatchItsDeclarationWritesNothing(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-mismatch")
	r.running(t, started.RunID, "pod-a")

	bad := uploadOf("the real bytes")
	bad.DeclaredDigest = "sha256:" + digestOf([]byte("other bytes"))
	_, err := r.svc.Put(context.Background(), producer(started.RunID, "pod-a"), bad)
	wantRunErr(t, err, runresults.ErrOutputMismatch, "a digest that does not match")
	if _, err := r.head(t, started.RunID, "pod-a"); !errors.Is(err, objectstore.ErrNoObject) {
		t.Fatalf("the key after a refused upload: %v, want empty", err)
	}
	r.put(t, started.RunID, "pod-a", "the real bytes")
}

// The service stopped after the store took the upload and before it recorded it: the next
// pass reads the key back and records the output, and the run succeeds on it.
func TestUploadTakenByTheStoreButNotRecordedIsRecoveredByReadingTheKey(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-crash")
	r.granted(t, started.RunID, "pod-a")
	content := []byte("survived the crash")
	key := runresults.OutputKey(wfrTenant, started.RunID, "pod-a")
	version, err := r.store.CreateIfAbsent(context.Background(), r.bucket, key, bytes.NewReader(content), int64(len(content)),
		map[string]string{"loopscale-kind": "output", "loopscale-declared-digest": digestOf(content), "loopscale-declared-size": "18"})
	if err != nil {
		t.Fatal(err)
	}
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	wantState(t, r.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "an upload the service never recorded")

	if n := r.resolve(t); n != 1 {
		t.Fatalf("resolved %d intents, want 1", n)
	}
	run := r.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "the recovered output")
	out, err := r.cell.Output(context.Background(), run.WinnerOutputID)
	if err != nil {
		t.Fatal(err)
	}
	if out.ObjectVersion != version || out.Digest != digestOf(content) {
		t.Fatalf("recorded version %s digest %s, want %s %s", out.ObjectVersion, out.Digest, version, digestOf(content))
	}
}

// A producer that failed leaves its key empty: the service seals it with a create of its
// own, and a PUT with the producer's authorization that lands afterwards loses (SealHolds).
func TestSealTakesTheEmptyKeyOfAFailedProducerAndALatePutLoses(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-seal")
	r.granted(t, started.RunID, "pod-a", "pod-b")
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-b"),
		ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}))

	if n := r.resolve(t); n != 1 {
		t.Fatalf("resolved %d intents, want the failed producer's only", n)
	}
	head, err := r.head(t, started.RunID, "pod-a")
	if err != nil || head.Metadata["loopscale-kind"] != "seal" {
		t.Fatalf("the failed producer's key holds %+v (%v), want the seal", head, err)
	}
	if _, err := r.head(t, started.RunID, "pod-b"); !errors.Is(err, objectstore.ErrNoObject) {
		t.Fatalf("the key of a succeeded producer whose run may still use it was touched: %v", err)
	}
	_, err = r.svc.Put(context.Background(), producer(started.RunID, "pod-a"), uploadOf("too late"))
	if !errors.Is(err, runresults.ErrKeySealed) && !errors.Is(err, runresults.ErrGrantRefused) {
		t.Fatalf("a put after the seal: %v, want refused", err)
	}
	// The store itself refuses the producer's create at a sealed key.
	_, err = r.store.CreateIfAbsent(context.Background(), r.bucket, runresults.OutputKey(wfrTenant, started.RunID, "pod-a"),
		strings.NewReader("too late"), 8, map[string]string{"loopscale-kind": "output"})
	if !errors.Is(err, objectstore.ErrKeyTaken) {
		t.Fatalf("a conditional create at the sealed key: %v, want ErrKeyTaken", err)
	}
}

// A PUT that lands after the seal was allowed but before the service's create: the
// producer's object took the key, so the pass records it rather than a seal, and a failed
// producer's output never wins.
func TestPutThatTakesTheKeyBeforeTheSealIsRecorded(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-race")
	r.granted(t, started.RunID, "pod-a")
	r.report(t, complete(reportOf(started.RunID, 1), ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}))
	if ok, err := r.cell.MaySeal(context.Background(), started.RunID, "pod-a"); err != nil || !ok {
		t.Fatalf("may seal the failed producer's key: %v, %v", ok, err)
	}
	content := []byte("in flight")
	if _, err := r.store.CreateIfAbsent(context.Background(), r.bucket, runresults.OutputKey(wfrTenant, started.RunID, "pod-a"),
		bytes.NewReader(content), int64(len(content)),
		map[string]string{"loopscale-kind": "output", "loopscale-declared-digest": digestOf(content), "loopscale-declared-size": "9"}); err != nil {
		t.Fatal(err)
	}
	if n := r.resolve(t); n != 1 {
		t.Fatalf("resolved %d intents, want 1", n)
	}
	head, err := r.head(t, started.RunID, "pod-a")
	if err != nil || head.Metadata["loopscale-kind"] != "output" {
		t.Fatalf("the key holds %+v (%v), want the producer's output", head, err)
	}
	run := r.get(t, started.RunID)
	if run.State == ports.WorkflowRunSucceeded {
		t.Fatal("a failed producer's output won")
	}
}

// Cancelling between the upload and its record: the record lands after Cancelling, and no
// success and no successor follow.
func TestCancelBetweenUploadAndRecordLeavesNoSuccessor(t *testing.T) {
	r := newResultsFixture(t)
	env, rev := r.environment(t, wfrTenant, "res-cancel")
	started := r.start(t, startRequest(wfrTenant, env, rev, "res-cancel", "plan", "act"))
	r.granted(t, started.RunID, "pod-a")
	content := []byte("uploaded")
	if _, err := r.store.CreateIfAbsent(context.Background(), r.bucket, runresults.OutputKey(wfrTenant, started.RunID, "pod-a"),
		bytes.NewReader(content), int64(len(content)),
		map[string]string{"loopscale-kind": "output", "loopscale-declared-digest": digestOf(content), "loopscale-declared-size": "8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	r.resolve(t)
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	wantState(t, r.get(t, started.RunID), ports.WorkflowRunCancelling, "a record after the cancellation")
	if runs := r.runsOfWorkflow(t, started.WorkflowID); len(runs) != 1 {
		t.Fatalf("the workflow has %d runs, want no successor", len(runs))
	}
}

// After the terminal, a losing output's key gets the service's tombstone and the losing
// version is removed; the winner is untouched, the key never empties, and a second pass
// does nothing (KeepWinner, KeyStaysOccupied).
func TestCollectionTombstonesTheLoserAndKeepsTheWinner(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-collect")
	r.running(t, started.RunID, "pod-a", "pod-b")
	winner := r.put(t, started.RunID, "pod-a", "first")
	loser := r.put(t, started.RunID, "pod-b", "second")
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a"), succeeded("pod-b")))
	run := r.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "two succeeded producers")
	if run.WinnerOutputID != winner.OutputID {
		t.Fatalf("the winner is %s, want the first recorded %s", run.WinnerOutputID, winner.OutputID)
	}

	ctx := context.Background()
	n, err := r.svc.CollectOutputs(ctx, 100)
	if err != nil || n != 1 {
		t.Fatalf("collected %d (%v), want the loser only", n, err)
	}
	head, err := r.head(t, started.RunID, "pod-b")
	if err != nil || head.Metadata["loopscale-kind"] != "tombstone" {
		t.Fatalf("the loser's key holds %+v (%v), want the tombstone", head, err)
	}
	for _, v := range r.versions(t, started.RunID, "pod-b") {
		if v.VersionID == loser.ObjectVersion {
			t.Fatalf("the losing version %s is still in the bucket", loser.ObjectVersion)
		}
	}
	if head, err := r.head(t, started.RunID, "pod-a"); err != nil || head.VersionID != winner.ObjectVersion {
		t.Fatalf("the winner's key holds %+v (%v), want version %s", head, err, winner.ObjectVersion)
	}
	if n, err := r.svc.CollectOutputs(ctx, 100); err != nil || n != 0 {
		t.Fatalf("a second pass collected %d (%v), want 0", n, err)
	}
	_, err = r.store.CreateIfAbsent(ctx, r.bucket, runresults.OutputKey(wfrTenant, started.RunID, "pod-b"),
		strings.NewReader("again"), 5, map[string]string{"loopscale-kind": "output"})
	if !errors.Is(err, objectstore.ErrKeyTaken) {
		t.Fatalf("a create at the tombstoned key: %v, want ErrKeyTaken", err)
	}
}

// The probe the output deadline counts on fails on a bucket that does not keep versions.
func TestProbeRefusesABucketWithoutVersioning(t *testing.T) {
	r := newResultsFixture(t)
	if err := r.svc.Probe(context.Background()); err != nil {
		t.Fatalf("probe of a versioned bucket: %v", err)
	}
	if err := r.admin.SuspendVersioning(context.Background(), r.bucket); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Probe(context.Background()); err == nil {
		t.Fatal("the probe passed on a bucket whose versioning is suspended")
	}
}

// A request from a cell that does not hold the run learns nothing and writes nothing.
func TestOutputFromAnotherCellIsNotFound(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-cell")
	r.running(t, started.RunID, "pod-a")
	p := producer(started.RunID, "pod-a")
	p.CellID = "cell-1"
	_, err := r.svc.Put(context.Background(), p, uploadOf("x"))
	wantRunErr(t, err, ports.ErrRunNotFound, "an output from another cell")
	if _, err := r.head(t, started.RunID, "pod-a"); !errors.Is(err, objectstore.ErrNoObject) {
		t.Fatalf("the key after a refused request: %v, want empty", err)
	}
}

// An output over the service's limit is refused before anything is read or recorded.
func TestOutputOverTheLimitIsRefused(t *testing.T) {
	r := newResultsFixture(t)
	started := r.startOne(t, "res-limit")
	r.running(t, started.RunID, "pod-a")
	big := strings.Repeat("x", int(r.svc.MaxOutputBytes)+1)
	_, err := r.svc.Put(context.Background(), producer(started.RunID, "pod-a"), uploadOf(big))
	wantRunErr(t, err, runresults.ErrOutputTooLarge, "an output over the limit")
}

// A replacement names the exact object it replaces: once the key holds another version, the
// store refuses it, so a tombstone never lands on an object the collection did not read.
func TestReplaceRefusesAKeyThatChangedSinceItWasRead(t *testing.T) {
	r := newResultsFixture(t)
	ctx := context.Background()
	key := "runs/" + wfrTenant + "/replace/output"
	if _, err := r.store.CreateIfAbsent(ctx, r.bucket, key, strings.NewReader("one"), 3, nil); err != nil {
		t.Fatal(err)
	}
	read, err := r.store.Head(ctx, r.bucket, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.ReplaceIfMatch(ctx, r.bucket, key, read.ETag, strings.NewReader("two"), 3, nil); err != nil {
		t.Fatalf("replace the object it read: %v", err)
	}
	_, err = r.store.ReplaceIfMatch(ctx, r.bucket, key, read.ETag, strings.NewReader("three"), 5, nil)
	if !errors.Is(err, objectstore.ErrKeyTaken) {
		t.Fatalf("replace with the ETag of an object the key no longer holds: %v, want ErrKeyTaken", err)
	}
}

// The input goes only to a pod of the run's bound Job.
func TestInputRefusesAPodOfAnotherJob(t *testing.T) {
	r := newResultsFixture(t)
	env, rev := r.environment(t, wfrTenant, "res-input-job")
	started := r.start(t, startRequest(wfrTenant, env, rev, "res-input-job", "plan", "act"))
	r.running(t, started.RunID, "pod-a")
	r.put(t, started.RunID, "pod-a", "the plan")
	r.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	second := r.runsOfWorkflow(t, started.WorkflowID)[1].RunID
	r.running(t, second, "pod-b")
	p := producer(second, "pod-b")
	p.JobUID = "job-other"
	if _, err := r.svc.Input(context.Background(), p); !errors.Is(err, runresults.ErrGrantRefused) {
		t.Fatalf("the input asked by a pod of another Job: %v, want ErrGrantRefused", err)
	}
}
