// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testNS = "loop-runtime-tenant-databases"

func cnpgObject(kind, name string, fields map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": testNS},
	}
	for k, v := range fields {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

func fakeDynamic(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		clustersGVR: "ClusterList",
		backupsGVR:  "BackupList",
	}, objects...)
}

func runningCluster() *unstructured.Unstructured {
	return cnpgObject("Cluster", "tenant-postgres-1", map[string]any{
		"spec": map[string]any{
			"imageName": "ghcr.io/cloudnative-pg/postgresql:17",
			"storage":   map[string]any{"size": "10Gi", "storageClass": "gp3"},
			"plugins": []any{map[string]any{
				"name":       pluginName,
				"parameters": map[string]any{"barmanObjectName": "tenant-postgres-1-store", "serverName": "tenant-postgres-1"},
			}},
			"serviceAccountTemplate": map[string]any{"metadata": map[string]any{
				"annotations": map[string]any{"eks.amazonaws.com/role-arn": "arn:aws:iam::000000000000:role/restore"},
			}},
		},
		"status": map[string]any{"currentPrimary": "tenant-postgres-1-1", "phase": "Cluster in healthy state"},
	})
}

func backup(name, cluster, phase, stoppedAt string) *unstructured.Unstructured {
	status := map[string]any{"phase": phase}
	if stoppedAt != "" {
		status["stoppedAt"] = stoppedAt
	}
	return cnpgObject("Backup", name, map[string]any{
		"spec":   map[string]any{"cluster": map[string]any{"name": cluster}},
		"status": status,
	})
}

// execCall is one command a fake executor was asked to run.
type execCall struct {
	pod, container string
	command        []string
	stdin          string
}

// fakeExec answers each command by its program name.
type fakeExec struct {
	mu      sync.Mutex
	calls   []execCall
	answers map[string]func(stdin io.Reader, stdout, stderr io.Writer) error
}

func (f *fakeExec) Exec(_ context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if namespace != testNS {
		return fmt.Errorf("exec in namespace %s", namespace)
	}
	answer := f.answers[command[0]]
	if answer == nil {
		return fmt.Errorf("unexpected command %v", command)
	}
	var in bytes.Buffer
	var reader io.Reader
	if stdin != nil {
		reader = io.TeeReader(stdin, &in)
	}
	err := answer(reader, stdout, stderr)
	f.mu.Lock()
	f.calls = append(f.calls, execCall{pod: pod, container: container, command: command, stdin: in.String()})
	f.mu.Unlock()
	return err
}

func kubeAPI(d *dynamicfake.FakeDynamicClient, e Executor) KubeAPI {
	return KubeAPI{Dynamic: d, Exec: e, Namespace: testNS, Cluster: "tenant-postgres-1", Poll: time.Millisecond, DeleteTimeout: time.Second}
}

func TestKubeAPISourceReadsTheRunningCluster(t *testing.T) {
	src, err := kubeAPI(fakeDynamic(runningCluster()), nil).Source(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Source{
		Name: "tenant-postgres-1", Namespace: testNS, Image: "ghcr.io/cloudnative-pg/postgresql:17",
		StorageSize: "10Gi", StorageClass: "gp3", RoleARN: "arn:aws:iam::000000000000:role/restore",
		Primary: "tenant-postgres-1-1", ObjectStore: "tenant-postgres-1-store", ServerName: "tenant-postgres-1",
	}
	if src != want {
		t.Fatalf("source = %+v, want %+v", src, want)
	}
}

func TestKubeAPISourceRefusesAClusterWithoutBackups(t *testing.T) {
	c := runningCluster()
	unstructured.RemoveNestedField(c.Object, "spec", "plugins")
	if _, err := kubeAPI(fakeDynamic(c), nil).Source(context.Background()); !errors.Is(err, ErrNotBackedUp) {
		t.Fatalf("err = %v, want ErrNotBackedUp", err)
	}
}

func TestKubeAPIReadsOnlyTheClustersCompletedBackups(t *testing.T) {
	d := fakeDynamic(
		backup("b-other", "tenant-postgres-2", "completed", "2026-12-01T03:00:00Z"),
		backup("b-failed", "tenant-postgres-1", "failed", "2026-12-02T03:00:00Z"),
		backup("b-running", "tenant-postgres-1", "running", ""),
		backup("b-done", "tenant-postgres-1", "completed", "2026-12-03T03:06:00Z"),
	)
	k := kubeAPI(d, nil)
	ctx := context.Background()
	if ok, err := k.HasCompletedBackup(ctx); err != nil || !ok {
		t.Fatalf("HasCompletedBackup = %v, %v", ok, err)
	}
	for _, c := range []struct {
		at   string
		want bool
	}{
		{"2026-12-03T03:05:59Z", false}, // only the other cluster's and a failed backup end before it
		{"2026-12-03T03:06:00Z", true},
		{"2026-12-04T10:00:00Z", true},
	} {
		at, _ := time.Parse(time.RFC3339, c.at)
		if got, err := k.BackupBefore(ctx, at); err != nil || got != c.want {
			t.Errorf("BackupBefore(%s) = %v, %v; want %v", c.at, got, err, c.want)
		}
	}
	if ok, _ := kubeAPI(fakeDynamic(backup("b", "tenant-postgres-1", "running", "")), nil).HasCompletedBackup(ctx); ok {
		t.Fatal("a running backup counted as completed")
	}
}

func TestKubeAPISQLRunsPsqlAsTheSuperuserInThePostgresContainer(t *testing.T) {
	e := &fakeExec{answers: map[string]func(io.Reader, io.Writer, io.Writer) error{
		"psql": func(_ io.Reader, stdout, _ io.Writer) error { _, err := io.WriteString(stdout, "42\n"); return err },
	}}
	out, err := kubeAPI(fakeDynamic(), e).SQL(context.Background(), "tenant-postgres-1-1", "db_abc", "SELECT 42")
	if err != nil || out != "42" {
		t.Fatalf("SQL = %q, %v", out, err)
	}
	got := e.calls[0]
	want := []string{"psql", "-U", "postgres", "-d", "db_abc", "-At", "-v", "ON_ERROR_STOP=1", "-c", "SELECT 42"}
	if got.pod != "tenant-postgres-1-1" || got.container != "postgres" || strings.Join(got.command, " ") != strings.Join(want, " ") {
		t.Fatalf("exec = %+v", got)
	}
}

func TestKubeAPISQLFailureCarriesPsqlsMessage(t *testing.T) {
	e := &fakeExec{answers: map[string]func(io.Reader, io.Writer, io.Writer) error{
		"psql": func(_ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "ERROR:  database \"db_x\" does not exist\n")
			return errors.New("command terminated with exit code 2")
		},
	}}
	_, err := kubeAPI(fakeDynamic(), e).SQL(context.Background(), "p", "db_x", "SELECT 1")
	if err == nil || !strings.Contains(err.Error(), `database "db_x" does not exist`) {
		t.Fatalf("err = %v", err)
	}
}

func TestKubeAPIAppliesTheRecoveryClusterWithServerSideApply(t *testing.T) {
	d := fakeDynamic()
	var patched []string
	d.PrependReactor("patch", "clusters", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.PatchAction)
		if p.GetPatchType() != types.ApplyPatchType {
			return true, nil, fmt.Errorf("patch type %s", p.GetPatchType())
		}
		patched = append(patched, p.GetNamespace()+"/"+p.GetName()+" "+string(p.GetPatch()))
		return true, &unstructured.Unstructured{}, nil
	})
	src, _ := sourceFromJSON("tenant-postgres-1", testNS, mustJSON(t, runningCluster()))
	manifest, err := recoveryManifest(src, "tenant-postgres-1-restore", time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := kubeAPI(d, nil).Apply(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	if len(patched) != 1 || !strings.HasPrefix(patched[0], testNS+"/tenant-postgres-1-restore ") ||
		!strings.Contains(patched[0], `"targetTime":"2026-12-04T10:00:00Z"`) {
		t.Fatalf("applied = %v", patched)
	}
}

// The restore account may change one cluster and nothing else; a manifest that names
// another kind or namespace is a bug, and nothing of it is sent.
func TestKubeAPIApplyRefusesAnythingButAClusterInItsNamespace(t *testing.T) {
	for name, manifest := range map[string]string{
		"another kind":      "apiVersion: v1\nkind: Secret\nmetadata:\n  name: x\n  namespace: " + testNS + "\n",
		"another namespace": "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: x\n  namespace: default\n",
		"two documents":     "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: a\n  namespace: " + testNS + "\n---\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: b\n  namespace: " + testNS + "\n",
	} {
		d := fakeDynamic()
		if err := kubeAPI(d, nil).Apply(context.Background(), []byte(manifest)); err == nil {
			t.Errorf("%s: applied", name)
		}
		for _, a := range d.Actions() {
			if a.GetVerb() == "patch" || a.GetVerb() == "create" {
				t.Errorf("%s: sent %s", name, a.GetVerb())
			}
		}
	}
}

func TestKubeAPIPhaseIsTheClustersStatusPhase(t *testing.T) {
	k := kubeAPI(fakeDynamic(runningCluster()), nil)
	if p, err := k.Phase(context.Background(), "tenant-postgres-1"); err != nil || p != "Cluster in healthy state" {
		t.Fatalf("Phase = %q, %v", p, err)
	}
	if _, err := k.Phase(context.Background(), "absent"); err == nil {
		t.Fatal("Phase of an absent cluster succeeded")
	}
}

func TestKubeAPIDeleteWaitsUntilTheClusterIsGone(t *testing.T) {
	restore := cnpgObject("Cluster", "tenant-postgres-1-restore", nil)
	d := fakeDynamic(restore)
	// The operator's finalizer holds the object for two reads after the delete.
	reads := 0
	d.PrependReactor("delete", "clusters", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	d.PrependReactor("get", "clusters", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads <= 2 {
			return true, restore, nil
		}
		return true, nil, apierrors.NewNotFound(clustersGVR.GroupResource(), "tenant-postgres-1-restore")
	})
	if err := kubeAPI(d, nil).Delete(context.Background(), "tenant-postgres-1-restore"); err != nil {
		t.Fatal(err)
	}
	if reads != 3 {
		t.Fatalf("read the cluster %d times, want 3", reads)
	}
}

func TestKubeAPIDeleteOfAnAbsentClusterSucceeds(t *testing.T) {
	if err := kubeAPI(fakeDynamic(), nil).Delete(context.Background(), "tenant-postgres-1-restore"); err != nil {
		t.Fatal(err)
	}
}

func TestKubeAPIDeleteFailsWhenTheClusterStays(t *testing.T) {
	d := fakeDynamic(cnpgObject("Cluster", "stuck", nil))
	d.PrependReactor("delete", "clusters", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	k := kubeAPI(d, nil)
	k.DeleteTimeout = 20 * time.Millisecond
	if err := k.Delete(context.Background(), "stuck"); err == nil {
		t.Fatal("a cluster that never went away was reported deleted")
	}
}

func TestKubeAPICopyStreamsPgDumpIntoPgRestore(t *testing.T) {
	e := &fakeExec{answers: map[string]func(io.Reader, io.Writer, io.Writer) error{
		"pg_dump": func(_ io.Reader, stdout, _ io.Writer) error {
			_, err := io.WriteString(stdout, "PGDMP\x00binary")
			return err
		},
		"pg_restore": func(stdin io.Reader, _, _ io.Writer) error {
			_, err := io.Copy(io.Discard, stdin)
			return err
		},
	}}
	if err := kubeAPI(fakeDynamic(), e).Copy(context.Background(), "src-1", "db_abc", "dst-1", "db_abc_restoring"); err != nil {
		t.Fatal(err)
	}
	byProgram := map[string]execCall{}
	for _, c := range e.calls {
		byProgram[c.command[0]] = c
	}
	dump, restore := byProgram["pg_dump"], byProgram["pg_restore"]
	if dump.pod != "src-1" || strings.Join(dump.command, " ") != "pg_dump -U postgres --format=custom -d db_abc" {
		t.Fatalf("pg_dump = %+v", dump)
	}
	if restore.pod != "dst-1" || strings.Join(restore.command, " ") != "pg_restore -U postgres --exit-on-error -d db_abc_restoring" ||
		restore.stdin != "PGDMP\x00binary" {
		t.Fatalf("pg_restore = %+v", restore)
	}
}

func TestKubeAPICopyFailsWhenEitherSideFails(t *testing.T) {
	for name, failing := range map[string]string{"dump": "pg_dump", "restore": "pg_restore"} {
		e := &fakeExec{answers: map[string]func(io.Reader, io.Writer, io.Writer) error{
			"pg_dump": func(_ io.Reader, stdout, _ io.Writer) error {
				if failing == "pg_dump" {
					return errors.New("exit code 1")
				}
				_, err := io.WriteString(stdout, strings.Repeat("x", 1<<20))
				return err
			},
			"pg_restore": func(stdin io.Reader, _, _ io.Writer) error {
				if failing == "pg_restore" {
					return errors.New("exit code 1")
				}
				_, err := io.Copy(io.Discard, stdin)
				return err
			},
		}}
		err := kubeAPI(fakeDynamic(), e).Copy(context.Background(), "s", "db_a", "d", "db_b")
		if err == nil || !strings.Contains(err.Error(), failing) {
			t.Errorf("%s fails: err = %v", name, err)
		}
	}
}

func mustJSON(t *testing.T, u *unstructured.Unstructured) []byte {
	t.Helper()
	b, err := u.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var _ DatabasePlatform = KubeAPI{}

// A parameter grant needs the primary alone: a cluster without backups has one too.
func TestKubeAPIPrimaryIsTheClustersCurrentPrimary(t *testing.T) {
	c := runningCluster()
	unstructured.RemoveNestedField(c.Object, "spec", "plugins")
	primary, err := kubeAPI(fakeDynamic(c), nil).Primary(context.Background())
	if err != nil || primary != "tenant-postgres-1-1" {
		t.Fatalf("Primary = %q, %v; want tenant-postgres-1-1", primary, err)
	}

	unstructured.RemoveNestedField(c.Object, "status", "currentPrimary")
	if primary, err := kubeAPI(fakeDynamic(c), nil).Primary(context.Background()); err == nil {
		t.Errorf("Primary = %q for a cluster that reports none, want an error", primary)
	}
}

func TestKubeAPILatestBackupStartReadsTheBackupsStart(t *testing.T) {
	b := backup("b", "tenant-postgres-1", "completed", "2026-12-30T03:05:00Z")
	if err := unstructured.SetNestedField(b.Object, "2026-12-30T03:00:04Z", "status", "startedAt"); err != nil {
		t.Fatal(err)
	}
	got, err := kubeAPI(fakeDynamic(b), nil).LatestBackupStart(context.Background())
	if err != nil || !got.Equal(time.Date(2026, 12, 30, 3, 0, 4, 0, time.UTC)) {
		t.Errorf("LatestBackupStart = %v, %v", got, err)
	}
}
