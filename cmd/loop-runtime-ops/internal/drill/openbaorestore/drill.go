// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package openbaorestore proves that OpenBao can be restored from the snapshots its
// CronJob uploads (infra/helm/openbao-snapshot-agent). It writes a marker secret to the
// running vault, runs the CronJob once, takes the snapshot that run uploaded from the
// bucket, restores it into a scratch OpenBao server that unseals with the same seal,
// and reads the marker back from the scratch server. The scratch server downloads the
// snapshot itself, as a ServiceAccount whose role only reads the snapshots. The running
// vault is only written to (one kv secret); the scratch server keeps its data in an
// emptyDir and is deleted at the end.
package openbaorestore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// MarkerMount and MarkerPath hold the marker: a kv-v2 secret whose `run` field is the
	// run's id.
	MarkerMount = "secret"
	MarkerPath  = "restore-drill/marker"
	// ScratchName names the scratch server's Pod and ConfigMap.
	ScratchName = "openbao-restore-drill"
	// DrillServiceAccount is the scratch server's ServiceAccount (the openbao-snapshot-agent
	// chart). Its IRSA role, infra-live's identity/secrets-openbao-restore-drill, reads the
	// snapshots and nothing else of the bucket.
	DrillServiceAccount = "openbao-restore-drill"
	// snapshotPath is where the scratch server's init container downloads the snapshot.
	snapshotPath = "/work/drill.snap"
)

var (
	// ErrNoSnapshot: the CronJob ran and no snapshot newer than the marker reached the bucket.
	ErrNoSnapshot = errors.New("no snapshot uploaded after the marker")
	// ErrNoSeal: the running server's config has no seal stanza to unseal a copy with.
	ErrNoSeal = errors.New("no seal stanza in the running server's config")
	// ErrMarkerMismatch: the restored vault does not hold the marker written before the snapshot.
	ErrMarkerMismatch = errors.New("restored marker differs")
	// ErrIncompleteCopy: the copy of the snapshot in the scratch server is not the object
	// in the bucket.
	ErrIncompleteCopy = errors.New("the copy of the snapshot in the scratch server is not the one in the bucket")
	// ErrSnapshotKey: the newest object's key is not a plain object name, and it would be
	// written into the scratch server's manifest.
	ErrSnapshotKey = errors.New("the snapshot's key is not a plain object name")
)

// plainKey is an object key the scratch manifest can carry as it is: no quote, space or line
// break, and every path segment starts with a letter or digit, so none is a parent directory.
var plainKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// Snapshot is one object the CronJob uploaded.
type Snapshot struct {
	Key          string
	LastModified time.Time
	Size         int64
}

// Platform is what the drill runs against: the running vault, the CronJob, the bucket
// and the scratch server.
type Platform interface {
	// ServerConfig is the HCL the running server was started with.
	ServerConfig(ctx context.Context) (string, error)
	// Bao runs the bao CLI with a token in a pod's container and returns its trimmed stdout.
	Bao(ctx context.Context, pod, token string, args ...string) (string, error)
	// RunSnapshotJob creates a Job from the snapshot CronJob, waits until it completes
	// and deletes it.
	RunSnapshotJob(ctx context.Context, job string, timeout time.Duration) error
	// Snapshots lists the objects in the CronJob's bucket.
	Snapshots(ctx context.Context) ([]Snapshot, error)
	// Source is where the scratch server downloads a snapshot from: the CronJob's bucket,
	// with the AWS CLI image its upload container runs.
	Source(ctx context.Context) (Source, error)
	// CheckCopy reports, from inside the pod, the size of the file at path and whether the
	// archive opens and its SHA256SUMS match the files it holds.
	CheckCopy(ctx context.Context, pod, path string) (CopyCheck, error)
	Apply(ctx context.Context, manifest []byte) error
	WaitReady(ctx context.Context, pod string, timeout time.Duration) error
	// DeleteScratch removes the scratch Pod and ConfigMap and waits until they are gone.
	DeleteScratch(ctx context.Context) error
}

// Options bound the drill.
type Options struct {
	// Pod is the running server the marker is written to.
	Pod string
	// RootToken reads and writes the marker on both servers: a restored vault keeps the
	// tokens of the vault it was taken from.
	RootToken string
	// Image is the scratch server's image, the running server's.
	Image   string
	Timeout time.Duration
	Poll    time.Duration
	// RunID identifies the marker; the caller derives it from the clock.
	RunID string
	Now   func() time.Time
}

// Source is the bucket the snapshots are in and the image that downloads one.
type Source struct {
	Bucket        string
	DownloadImage string
}

// CopyCheck is what the scratch server found in its copy of a snapshot.
type CopyCheck struct {
	Bytes int64
	// SumsMatch: the archive opened and its SHA256SUMS matched meta.json and state.bin.
	SumsMatch bool
	// Detail is what the check printed besides its answer, such as the error of tar.
	Detail string
}

// Report is what one drill observed.
type Report struct {
	RunID           string        `json:"run_id"`
	Snapshot        string        `json:"snapshot"`
	SnapshotBytes   int64         `json:"snapshot_bytes"`
	CopiedBytes     int64         `json:"copied_bytes"`
	SnapshotWait    time.Duration `json:"snapshot_wait_ns"`
	RestoreTime     time.Duration `json:"restore_time_ns"`
	MarkerRecovered bool          `json:"marker_recovered"`
}

// Run executes the drill. The scratch server is removed on every path that created it.
func Run(ctx context.Context, p Platform, opts Options) (report Report, err error) {
	report = Report{RunID: opts.RunID}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	config, err := p.ServerConfig(ctx)
	if err != nil {
		return report, fmt.Errorf("read the running server's config: %w", err)
	}
	seal, err := SealStanza(config)
	if err != nil {
		return report, err
	}

	// S3 keeps LastModified to the second: the snapshot must be newer than the second
	// before the marker was written.
	markedAt := now().Truncate(time.Second)
	if _, err := p.Bao(ctx, opts.Pod, opts.RootToken, "kv", "put", "-mount="+MarkerMount, MarkerPath, "run="+opts.RunID); err != nil {
		return report, fmt.Errorf("write the marker on %s: %w", opts.Pod, err)
	}

	start := now()
	if err := p.RunSnapshotJob(ctx, "openbao-snapshot-drill-"+start.UTC().Format("150405"), opts.Timeout); err != nil {
		return report, fmt.Errorf("run the snapshot CronJob: %w", err)
	}
	report.SnapshotWait = now().Sub(start)
	objects, err := p.Snapshots(ctx)
	if err != nil {
		return report, fmt.Errorf("list the snapshots: %w", err)
	}
	snap, ok := NewestSince(objects, markedAt)
	if !ok {
		return report, fmt.Errorf("%w (%d objects, marker at %s)", ErrNoSnapshot, len(objects), markedAt.Format(time.RFC3339))
	}
	report.Snapshot, report.SnapshotBytes = snap.Key, snap.Size
	if !plainKey.MatchString(snap.Key) {
		return report, fmt.Errorf("%w: %q", ErrSnapshotKey, snap.Key)
	}
	src, err := p.Source(ctx)
	if err != nil {
		return report, fmt.Errorf("find where the scratch server downloads %s from: %w", snap.Key, err)
	}

	if err := p.DeleteScratch(ctx); err != nil {
		return report, fmt.Errorf("remove a scratch server left by an earlier run: %w", err)
	}
	defer func() {
		// The caller's context may be done; the scratch server still has to go.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if derr := p.DeleteScratch(cleanup); derr != nil {
			err = errors.Join(err, fmt.Errorf("remove the scratch server: %w", derr))
		}
	}()
	start = now()
	if err := p.Apply(ctx, ScratchManifest(opts.Image, seal, src, snap.Key)); err != nil {
		return report, fmt.Errorf("create the scratch server: %w", err)
	}
	if err := p.WaitReady(ctx, ScratchName, opts.Timeout); err != nil {
		return report, fmt.Errorf("start the scratch server: %w", err)
	}
	if err := waitStatus(ctx, p, opts, func(s string) bool { return strings.Contains(s, `"initialized": false`) || strings.Contains(s, `"initialized": true`) }); err != nil {
		return report, fmt.Errorf("the scratch server does not answer: %w", err)
	}
	initOut, err := p.Bao(ctx, ScratchName, "", "operator", "init", "-recovery-shares=1", "-recovery-threshold=1", "-format=json")
	if err != nil {
		return report, fmt.Errorf("initialise the scratch server: %w", err)
	}
	scratchToken, err := rootTokenOf(initOut)
	if err != nil {
		return report, err
	}
	if err := waitStatus(ctx, p, opts, unsealed); err != nil {
		return report, fmt.Errorf("the scratch server did not unseal with the running server's seal: %w", err)
	}
	// Raft takes a moment to elect the single node after unsealing; a restore before
	// that answers "no leader".
	if err := poll(ctx, opts, func() (bool, error) {
		_, err := p.Bao(ctx, ScratchName, scratchToken, "operator", "raft", "list-peers")
		return err == nil, nil
	}); err != nil {
		return report, fmt.Errorf("the scratch server elected no leader: %w", err)
	}
	// The scratch server's init container downloaded the snapshot from the bucket before the
	// server started; no kubectl exec stream carries it (#1691). The restore starts only from
	// a copy of the bucket's size whose archive opens and matches its own SHA256SUMS: a copy
	// that does not is not the backup.
	check, err := p.CheckCopy(ctx, ScratchName, snapshotPath)
	if err != nil {
		return report, fmt.Errorf("check the copy of %s in the scratch server: %w", snap.Key, err)
	}
	report.CopiedBytes = check.Bytes
	if check.Bytes != snap.Size || !check.SumsMatch {
		sums := "match"
		if !check.SumsMatch {
			sums = "do not match: " + check.Detail
		}
		return report, fmt.Errorf("%w: %s has %d bytes in the scratch server and %d bytes in the bucket, and its SHA256SUMS %s",
			ErrIncompleteCopy, snap.Key, check.Bytes, snap.Size, sums)
	}
	if _, err := p.Bao(ctx, ScratchName, scratchToken, "operator", "raft", "snapshot", "restore", "-force", snapshotPath); err != nil {
		return report, fmt.Errorf("restore %s: %w", snap.Key, err)
	}
	if err := waitStatus(ctx, p, opts, unsealed); err != nil {
		return report, fmt.Errorf("the restored server did not unseal: %w", err)
	}
	var got string
	err = poll(ctx, opts, func() (bool, error) {
		out, err := p.Bao(ctx, ScratchName, opts.RootToken, "kv", "get", "-mount="+MarkerMount, "-field=run", MarkerPath)
		got = out
		return err == nil, nil
	})
	report.RestoreTime = now().Sub(start)
	if err != nil {
		return report, fmt.Errorf("read the marker from the restored server: %w", err)
	}
	if got != opts.RunID {
		return report, fmt.Errorf("%w: got %q, want %q", ErrMarkerMismatch, got, opts.RunID)
	}
	report.MarkerRecovered = true
	return report, nil
}

func unsealed(status string) bool { return strings.Contains(status, `"sealed": false`) }

// waitStatus polls `bao status -format=json` on the scratch server until ok holds. The
// command exits 2 while the server is sealed, so its output is judged, not its exit.
func waitStatus(ctx context.Context, p Platform, opts Options, ok func(string) bool) error {
	return poll(ctx, opts, func() (bool, error) {
		out, _ := p.Bao(ctx, ScratchName, "", "status", "-format=json")
		return ok(out), nil
	})
}

var errPollTimeout = errors.New("timed out")

func poll(ctx context.Context, opts Options, done func() (bool, error)) error {
	deadline := time.Now().Add(opts.Timeout)
	for {
		ok, err := done()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w after %s", errPollTimeout, opts.Timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(opts.Poll):
		}
	}
}

// NewestSince returns the newest snapshot modified at or after t.
func NewestSince(objects []Snapshot, t time.Time) (Snapshot, bool) {
	var best Snapshot
	found := false
	for _, o := range objects {
		if o.LastModified.Before(t) {
			continue
		}
		if !found || o.LastModified.After(best.LastModified) {
			best, found = o, true
		}
	}
	return best, found
}

// SealStanza returns the `seal "<type>" { ... }` block of an OpenBao config, so the
// scratch server unseals the way the running one does: a snapshot's keyring opens only
// under the seal it was taken with.
func SealStanza(config string) (string, error) {
	start := strings.Index(config, `seal "`)
	if start < 0 {
		return "", ErrNoSeal
	}
	open := strings.Index(config[start:], "{")
	if open < 0 {
		return "", ErrNoSeal
	}
	depth := 0
	for i := start + open; i < len(config); i++ {
		switch config[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return config[start : i+1], nil
			}
		}
	}
	return "", ErrNoSeal
}

func rootTokenOf(initJSON string) (string, error) {
	// `bao operator init -format=json` prints {"root_token": "...", ...}; the token is
	// never logged.
	const key = `"root_token":`
	i := strings.Index(initJSON, key)
	if i < 0 {
		return "", errors.New("the scratch server's init output has no root_token")
	}
	rest := strings.TrimSpace(initJSON[i+len(key):])
	if !strings.HasPrefix(rest, `"`) {
		return "", errors.New("the scratch server's root_token is not a string")
	}
	end := strings.Index(rest[1:], `"`)
	if end < 0 {
		return "", errors.New("the scratch server's root_token is not terminated")
	}
	return rest[1 : end+1], nil
}

// ScratchManifest is the scratch server: one Raft node on an emptyDir, a plain listener
// on loopback only (the drill reaches it by exec), and the running server's seal. Its init
// container downloads the snapshot key from the source's bucket into /work with the
// CronJob's AWS CLI. It runs as DrillServiceAccount, whose IRSA role reads the snapshots
// and, where the seal authenticates with IRSA, unwraps with the unseal key. Where the
// seal authenticates with an access key (staging), it reads the running server's.
func ScratchManifest(image, seal string, src Source, key string) []byte {
	indented := "    " + strings.ReplaceAll(strings.TrimSpace(seal), "\n", "\n    ")
	return []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: ` + ScratchName + `
  labels:
    app.kubernetes.io/name: ` + ScratchName + `
data:
  config.hcl: |
    disable_mlock = true
    listener "tcp" {
      address     = "127.0.0.1:8200"
      tls_disable = 1
    }
    storage "raft" {
      path    = "/openbao/data"
      node_id = "` + ScratchName + `"
    }
    api_addr     = "http://127.0.0.1:8200"
    cluster_addr = "http://127.0.0.1:8201"
` + indented + `
---
apiVersion: v1
kind: Pod
metadata:
  name: ` + ScratchName + `
  labels:
    app.kubernetes.io/name: ` + ScratchName + `
spec:
  serviceAccountName: ` + DrillServiceAccount + `
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 100
    runAsGroup: 1000
    fsGroup: 1000
    seccompProfile:
      type: RuntimeDefault
  initContainers:
    - name: download
      image: ` + src.DownloadImage + `
      command: ["aws", "s3", "cp", "--only-show-errors", "s3://` + src.Bucket + `/` + key + `", "` + snapshotPath + `"]
      env:
        - name: AWS_REGION
          value: us-east-1
        - name: HOME
          value: /tmp
      volumeMounts:
        - {name: work, mountPath: /work}
        - {name: tmp, mountPath: /tmp}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
  containers:
    - name: openbao
      image: ` + image + `
      command: ["bao", "server", "-config=/openbao/config/config.hcl"]
      env:
        - name: BAO_ADDR
          value: http://127.0.0.1:8200
        - name: AWS_REGION
          value: us-east-1
        - name: AWS_ACCESS_KEY_ID
          valueFrom:
            secretKeyRef: {name: openbao-aws-creds, key: access_key_id, optional: true}
        - name: AWS_SECRET_ACCESS_KEY
          valueFrom:
            secretKeyRef: {name: openbao-aws-creds, key: secret_access_key, optional: true}
      volumeMounts:
        - {name: config, mountPath: /openbao/config}
        - {name: data, mountPath: /openbao/data}
        - {name: work, mountPath: /work}
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
  volumes:
    - name: config
      configMap: {name: ` + ScratchName + `}
    - name: data
      emptyDir: {}
    - name: work
      emptyDir: {}
    - name: tmp
      emptyDir: {}
`)
}
