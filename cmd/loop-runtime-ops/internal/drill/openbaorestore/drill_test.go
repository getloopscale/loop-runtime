// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package openbaorestore

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const runningConfig = `
listener "tcp" {
  address = "[::]:8200"
}
storage "raft" {
  path = "/openbao/data"
  retry_join {
    leader_api_addr = "https://openbao-0.openbao-internal:8200"
  }
}
seal "awskms" {
  region = "us-east-1"
  kms_key_id = "arn:aws:kms:us-east-1:000000000000:key/unseal"
  endpoint = "https://172.29.0.1:9597"
}
service_registration "kubernetes" {}`

// vault is a fake Platform: a running server whose kv holds what was put, a snapshot
// that copies it at the moment the CronJob runs, and a scratch server that holds what
// was restored into it.
type vault struct {
	clock      time.Time
	running    map[string]string
	snapshots  map[string]map[string]string
	listing    []Snapshot
	scratch    map[string]string
	scratchUp  bool
	copied     string
	applied    string
	deletes    int
	restoreErr error
	restores   int
	// skipUpload makes the CronJob run without uploading anything.
	skipUpload bool
	// copyShort and copyExtra are bytes the copy into the scratch server loses or gains;
	// copyCorrupt makes its SHA256SUMS fail to match.
	copyShort, copyExtra int64
	copyCorrupt          bool
	checkErr             error
	sourceErr            error
}

func newVault() *vault {
	return &vault{clock: time.Date(2026, 12, 15, 2, 0, 0, 500, time.UTC), running: map[string]string{}, snapshots: map[string]map[string]string{}}
}

func (v *vault) now() time.Time { v.clock = v.clock.Add(time.Second); return v.clock }

func (v *vault) ServerConfig(context.Context) (string, error) { return runningConfig, nil }

func (v *vault) Bao(_ context.Context, pod, token string, args ...string) (string, error) {
	cmd := strings.Join(args, " ")
	switch {
	case pod == "openbao-0" && strings.HasPrefix(cmd, "kv put -mount=secret restore-drill/marker run="):
		v.running["run"] = strings.TrimPrefix(cmd, "kv put -mount=secret restore-drill/marker run=")
		return "", nil
	case pod == ScratchName && cmd == "status -format=json":
		return `{"initialized": true, "sealed": false}`, nil
	case pod == ScratchName && strings.HasPrefix(cmd, "operator init"):
		return `{"root_token": "scratch-token"}`, nil
	case pod == ScratchName && cmd == "operator raft list-peers":
		return "", nil
	case pod == ScratchName && strings.HasPrefix(cmd, "operator raft snapshot restore -force "):
		if token != "scratch-token" {
			return "", errors.New("permission denied")
		}
		v.restores++
		if v.restoreErr != nil {
			return "", v.restoreErr
		}
		v.scratch = v.snapshots[v.copied]
		return "", nil
	case pod == ScratchName && cmd == "kv get -mount=secret -field=run restore-drill/marker":
		if v.scratch == nil || token != "root-token" {
			return "", errors.New("no value")
		}
		return v.scratch["run"], nil
	}
	return "", errors.New("unexpected bao call: " + pod + " " + cmd)
}

func (v *vault) RunSnapshotJob(context.Context, string, time.Duration) error {
	if v.skipUpload {
		return nil
	}
	key := "openbao-" + v.clock.Format("20060102T150405Z") + ".snap"
	copyOf := map[string]string{}
	for k, val := range v.running {
		copyOf[k] = val
	}
	v.snapshots[key] = copyOf
	v.listing = append(v.listing, Snapshot{Key: key, LastModified: v.now().Truncate(time.Second), Size: 92888})
	return nil
}

func (v *vault) Snapshots(context.Context) ([]Snapshot, error) { return v.listing, nil }

func (v *vault) Source(context.Context) (Source, error) {
	if v.sourceErr != nil {
		return Source{}, v.sourceErr
	}
	return Source{Bucket: "loop-runtime-test-openbao-backups-000000000000", DownloadImage: "public.ecr.aws/aws-cli/aws-cli:2.32.0@sha256:4255"}, nil
}

// CheckCopy reports the copied snapshot: the bucket's size, less what the copy lost and
// plus what it gained, and sums that match only a copy that lost nothing and is not corrupt.
func (v *vault) CheckCopy(context.Context, string, string) (CopyCheck, error) {
	if v.checkErr != nil {
		return CopyCheck{}, v.checkErr
	}
	var size int64
	for _, o := range v.listing {
		if o.Key == v.copied {
			size = o.Size
		}
	}
	sums := v.copyShort == 0 && !v.copyCorrupt
	check := CopyCheck{Bytes: size - v.copyShort + v.copyExtra, SumsMatch: sums}
	if !sums {
		check.Detail = "tar: short read"
	}
	return check, nil
}

// Apply starts the scratch server, whose init container downloads the object its manifest
// names: that object is the one the restore sees.
func (v *vault) Apply(_ context.Context, m []byte) error {
	v.applied = string(m)
	v.scratchUp = true
	if k := downloadedKey.FindStringSubmatch(v.applied); k != nil {
		v.copied = k[1]
	}
	return nil
}

var downloadedKey = regexp.MustCompile(`"s3://loop-runtime-test-openbao-backups-000000000000/([^"]+)"`)

func (v *vault) WaitReady(context.Context, string, time.Duration) error { return nil }

func (v *vault) DeleteScratch(context.Context) error {
	v.deletes++
	v.scratchUp, v.scratch = false, nil
	return nil
}

func opts(v *vault) Options {
	return Options{Pod: "openbao-0", RootToken: "root-token", Image: "quay.io/openbao/openbao:2.5.4",
		Timeout: 50 * time.Millisecond, Poll: time.Millisecond, RunID: "20261215T020000.000000001Z", Now: v.now}
}

func TestRunRestoresTheMarkerWrittenBeforeTheSnapshot(t *testing.T) {
	v := newVault()
	report, err := Run(context.Background(), v, opts(v))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !report.MarkerRecovered || report.Snapshot == "" || report.SnapshotBytes != 92888 || report.CopiedBytes != 92888 {
		t.Errorf("report = %+v, want the marker recovered from the uploaded snapshot", report)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after the drill")
	}
	if !strings.Contains(v.applied, `kms_key_id = "arn:aws:kms:us-east-1:000000000000:key/unseal"`) {
		t.Errorf("the scratch server does not unseal with the running server's key:\n%s", v.applied)
	}
	if strings.Contains(v.applied, "retry_join") {
		t.Errorf("the scratch server would try to join the running cluster:\n%s", v.applied)
	}
}

func TestRunFailsWhenTheRestoredVaultLacksTheMarker(t *testing.T) {
	v := newVault()
	// An older snapshot, taken before the marker, is all the restore sees.
	v.snapshots["old.snap"] = map[string]string{"run": "an earlier run"}
	v.listing = []Snapshot{{Key: "old.snap", LastModified: v.clock.Add(-time.Hour), Size: 1}}
	v.skipUpload = true
	_, err := Run(context.Background(), v, opts(v))
	if !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("Run = %v, want ErrNoSnapshot: a snapshot older than the marker proves nothing", err)
	}
}

func TestRunReportsAMarkerThatDidNotComeBack(t *testing.T) {
	v := newVault()
	o := opts(v)
	// The snapshot carries the marker, then the running vault moves on: the restored
	// value must be the run's own id or the drill fails.
	v.running["run"] = "stale"
	inner := &stalePlatform{vault: v}
	_, err := Run(context.Background(), inner, o)
	if !errors.Is(err, ErrMarkerMismatch) {
		t.Fatalf("Run = %v, want ErrMarkerMismatch", err)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after a failed drill")
	}
}

// stalePlatform drops the marker write, so the snapshot holds an older value.
type stalePlatform struct{ *vault }

func (s *stalePlatform) Bao(ctx context.Context, pod, token string, args ...string) (string, error) {
	if pod == "openbao-0" && len(args) > 1 && args[0] == "kv" && args[1] == "put" {
		return "", nil
	}
	return s.vault.Bao(ctx, pod, token, args...)
}

func TestRunRemovesTheScratchServerWhenTheRestoreFails(t *testing.T) {
	v := newVault()
	v.restoreErr = errors.New("snapshot is corrupt")
	_, err := Run(context.Background(), v, opts(v))
	if err == nil || !strings.Contains(err.Error(), "snapshot is corrupt") {
		t.Fatalf("Run = %v, want the restore's error", err)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after a failed restore")
	}
}

func TestRunRefusesACopyShorterThanTheSnapshot(t *testing.T) {
	v := newVault()
	v.copyShort = 4000
	report, err := Run(context.Background(), v, opts(v))
	if !errors.Is(err, ErrIncompleteCopy) {
		t.Fatalf("Run = %v, want ErrIncompleteCopy", err)
	}
	for _, want := range []string{"88888 bytes", "92888 bytes", "tar: short read"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run = %v, want it to name %q", err, want)
		}
	}
	if v.restores != 0 {
		t.Errorf("snapshot restore ran %d times on a copy that does not match the bucket", v.restores)
	}
	if report.MarkerRecovered || report.CopiedBytes != 88888 {
		t.Errorf("report = %+v, want the copied bytes and no marker", report)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after a failed copy")
	}
}

func TestRunRefusesACopyOfAnotherSizeEvenWhenItsSumsMatch(t *testing.T) {
	v := newVault()
	v.copyExtra = 12
	_, err := Run(context.Background(), v, opts(v))
	if !errors.Is(err, ErrIncompleteCopy) || !strings.Contains(err.Error(), "92900 bytes") {
		t.Fatalf("Run = %v, want ErrIncompleteCopy naming the 92900 bytes that arrived", err)
	}
	if v.restores != 0 {
		t.Errorf("snapshot restore ran %d times on a copy of another size", v.restores)
	}
}

func TestRunRefusesACopyWhoseSumsDoNotMatch(t *testing.T) {
	v := newVault()
	v.copyCorrupt = true
	_, err := Run(context.Background(), v, opts(v))
	if !errors.Is(err, ErrIncompleteCopy) || !strings.Contains(err.Error(), "SHA256SUMS") {
		t.Fatalf("Run = %v, want ErrIncompleteCopy naming SHA256SUMS", err)
	}
	if v.restores != 0 {
		t.Errorf("snapshot restore ran %d times on a copy whose sums do not match", v.restores)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after a failed copy")
	}
}

func TestRunStopsWhenTheCopyCannotBeChecked(t *testing.T) {
	v := newVault()
	v.checkErr = errors.New("the copy check gave no size or no sums")
	_, err := Run(context.Background(), v, opts(v))
	if err == nil || !strings.Contains(err.Error(), "the copy check gave no size or no sums") {
		t.Fatalf("Run = %v, want the check's error", err)
	}
	if v.restores != 0 {
		t.Errorf("snapshot restore ran %d times on a copy nobody checked", v.restores)
	}
	if v.scratchUp {
		t.Error("the scratch server is still there after a failed check")
	}
}

// The scratch server downloads the snapshot itself, as a ServiceAccount whose role only reads
// the snapshots, so no kubectl exec stream carries it (#1691).
func TestScratchServerDownloadsTheSnapshotAsItsOwnServiceAccount(t *testing.T) {
	v := newVault()
	report, err := Run(context.Background(), v, opts(v))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var pod struct {
		Kind string
		Spec struct {
			ServiceAccountName string `yaml:"serviceAccountName"`
			InitContainers     []struct {
				Name         string
				Image        string
				Command      []string
				VolumeMounts []struct {
					Name      string
					MountPath string `yaml:"mountPath"`
				} `yaml:"volumeMounts"`
				SecurityContext struct {
					ReadOnlyRootFilesystem bool `yaml:"readOnlyRootFilesystem"`
				} `yaml:"securityContext"`
			} `yaml:"initContainers"`
		}
	}
	for _, doc := range strings.Split(v.applied, "\n---\n") {
		if err := yaml.Unmarshal([]byte(doc), &pod); err != nil {
			t.Fatalf("the scratch manifest does not parse: %v\n%s", err, doc)
		}
		if pod.Kind == "Pod" {
			break
		}
	}
	if pod.Kind != "Pod" {
		t.Fatalf("the scratch manifest has no Pod:\n%s", v.applied)
	}
	if pod.Spec.ServiceAccountName != DrillServiceAccount || DrillServiceAccount != "openbao-restore-drill" {
		t.Errorf("the scratch server runs as %q, want openbao-restore-drill, whose role only reads the snapshots", pod.Spec.ServiceAccountName)
	}
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("init containers = %+v, want the one download", pod.Spec.InitContainers)
	}
	dl := pod.Spec.InitContainers[0]
	want := []string{"aws", "s3", "cp", "--only-show-errors", "s3://loop-runtime-test-openbao-backups-000000000000/" + report.Snapshot, snapshotPath}
	if dl.Image != "public.ecr.aws/aws-cli/aws-cli:2.32.0@sha256:4255" || strings.Join(dl.Command, " ") != strings.Join(want, " ") {
		t.Errorf("download = %s %q, want the CronJob's AWS CLI running %q", dl.Image, dl.Command, want)
	}
	mounts := map[string]string{}
	for _, m := range dl.VolumeMounts {
		mounts[m.MountPath] = m.Name
	}
	if mounts["/work"] != "work" || mounts["/tmp"] != "tmp" || !dl.SecurityContext.ReadOnlyRootFilesystem {
		t.Errorf("download mounts %v, read-only root %v: want /work shared with the server and /tmp for the CLI", mounts, dl.SecurityContext.ReadOnlyRootFilesystem)
	}
	if v.copied != report.Snapshot {
		t.Errorf("the scratch server downloaded %q, want the snapshot taken after the marker, %q", v.copied, report.Snapshot)
	}
}

func TestRunStopsWhenTheSourceCannotBeRead(t *testing.T) {
	v := newVault()
	v.sourceErr = errors.New("the CronJob has no container with S3_URI")
	_, err := Run(context.Background(), v, opts(v))
	if err == nil || !strings.Contains(err.Error(), "the CronJob has no container with S3_URI") {
		t.Fatalf("Run = %v, want the source's error", err)
	}
	if v.applied != "" {
		t.Error("the scratch server was created with no bucket to download from")
	}
}

func TestRunRefusesASnapshotKeyThatIsNotAPlainObjectName(t *testing.T) {
	for _, key := range []string{`openbao-1.snap" ; touch /x "`, "openbao-1.snap\n  - name: other", "../openbao-1.snap", ""} {
		v := newVault()
		v.skipUpload = true
		v.listing = []Snapshot{{Key: key, LastModified: v.clock.Add(time.Hour), Size: 92888}}
		_, err := Run(context.Background(), v, opts(v))
		if !errors.Is(err, ErrSnapshotKey) {
			t.Errorf("Run with key %q = %v, want ErrSnapshotKey", key, err)
		}
		if v.scratchUp || v.applied != "" {
			t.Errorf("key %q reached the scratch manifest", key)
		}
	}
}

func TestSealStanzaKeepsNestedBlocksAndRefusesAConfigWithoutOne(t *testing.T) {
	got, err := SealStanza(runningConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, `seal "awskms" {`) || !strings.HasSuffix(got, "}") || strings.Contains(got, "service_registration") {
		t.Errorf("SealStanza = %q", got)
	}
	if _, err := SealStanza(`storage "raft" {}`); !errors.Is(err, ErrNoSeal) {
		t.Errorf("SealStanza without a seal = %v, want ErrNoSeal", err)
	}
}

func TestSourceOfCronJobReadsTheUploadDestinationAndItsImage(t *testing.T) {
	raw := []byte(`{"spec":{"jobTemplate":{"spec":{"template":{"spec":{"containers":[{"name":"upload","image":"public.ecr.aws/aws-cli/aws-cli:2.32.0@sha256:4255","env":[{"name":"S3_URI","value":"s3://loop-runtime-staging-openbao-backups-000000000000/"}]}]}}}}}}`)
	src, prefix, err := SourceOfCronJob(raw)
	if err != nil || src.Bucket != "loop-runtime-staging-openbao-backups-000000000000" || prefix != "" || src.DownloadImage != "public.ecr.aws/aws-cli/aws-cli:2.32.0@sha256:4255" {
		t.Errorf("SourceOfCronJob = %+v, %q, %v", src, prefix, err)
	}
	noImage := []byte(`{"spec":{"jobTemplate":{"spec":{"template":{"spec":{"containers":[{"name":"upload","env":[{"name":"S3_URI","value":"s3://b/"}]}]}}}}}}`)
	if _, _, err := SourceOfCronJob(noImage); err == nil {
		t.Error("SourceOfCronJob took an upload container without an image: the scratch server would have no CLI to download with")
	}
}

func TestParseListingOfAnEmptyBucket(t *testing.T) {
	got, err := parseListing(nil)
	if err != nil || len(got) != 0 {
		t.Errorf("parseListing(empty) = %v, %v", got, err)
	}
	got, err = parseListing([]byte(`{"Contents":[{"Key":"a.snap","LastModified":"2026-12-15T02:00:01+00:00","Size":3}]}`))
	if err != nil || len(got) != 1 || got[0].Size != 3 {
		t.Errorf("parseListing = %v, %v", got, err)
	}
}
