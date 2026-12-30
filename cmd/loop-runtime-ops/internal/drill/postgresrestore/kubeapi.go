// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

var (
	clustersGVR = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	backupsGVR  = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "backups"}
)

// fieldManager names this tool in the managed fields of what it applies.
const fieldManager = "loop-runtime-ops"

// Executor runs a command in a container of a pod, with the given streams attached.
type Executor interface {
	Exec(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// KubeAPI is the Platform over the Kubernetes API, with no kubectl: the restore Job's image
// carries only this binary. It reads and changes CloudNativePG objects through the dynamic
// client and runs psql, pg_dump and pg_restore in the database pods through the exec
// subresource, as the restore service account.
type KubeAPI struct {
	Dynamic   dynamic.Interface
	Exec      Executor
	Namespace string
	Cluster   string
	// DeleteTimeout bounds the wait for a deleted Cluster to be gone (default 180s, as the
	// kubectl Platform's --timeout).
	DeleteTimeout time.Duration
	// Poll is the interval of that wait (default 2s).
	Poll time.Duration
}

// NewKubeAPI builds the Platform from a client configuration.
func NewKubeAPI(cfg *rest.Config, namespace, cluster string) (KubeAPI, error) {
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return KubeAPI{}, fmt.Errorf("build the dynamic client: %w", err)
	}
	core, err := rest.RESTClientFor(restConfigForCore(cfg))
	if err != nil {
		return KubeAPI{}, fmt.Errorf("build the core client: %w", err)
	}
	return KubeAPI{Dynamic: d, Exec: podExecutor{config: cfg, core: core}, Namespace: namespace, Cluster: cluster}, nil
}

func restConfigForCore(cfg *rest.Config) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.GroupVersion = &corev1.SchemeGroupVersion
	c.APIPath = "/api"
	c.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	return c
}

func (k KubeAPI) clusters() dynamic.ResourceInterface {
	return k.Dynamic.Resource(clustersGVR).Namespace(k.Namespace)
}

// Source reads the running cluster.
func (k KubeAPI) Source(ctx context.Context) (Source, error) {
	obj, err := k.clusters().Get(ctx, k.Cluster, metav1.GetOptions{})
	if err != nil {
		return Source{}, fmt.Errorf("get cluster %s: %w", k.Cluster, err)
	}
	raw, err := obj.MarshalJSON()
	if err != nil {
		return Source{}, fmt.Errorf("encode cluster %s: %w", k.Cluster, err)
	}
	return sourceFromJSON(k.Cluster, k.Namespace, raw)
}

// Primary is the pod the cluster reports as its current primary.
func (k KubeAPI) Primary(ctx context.Context) (string, error) {
	obj, err := k.clusters().Get(ctx, k.Cluster, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get cluster %s: %w", k.Cluster, err)
	}
	primary, _, err := unstructured.NestedString(obj.Object, "status", "currentPrimary")
	if err != nil {
		return "", fmt.Errorf("read the primary of cluster %s: %w", k.Cluster, err)
	}
	if primary == "" {
		return "", fmt.Errorf("cluster %s reports no current primary", k.Cluster)
	}
	return primary, nil
}

// backupLines lists the namespace's Backups as "<cluster> <phase> <stoppedAt>" lines, the
// shape completedBackupBefore reads.
func (k KubeAPI) backupLines(ctx context.Context) (string, error) {
	list, err := k.Dynamic.Resource(backupsGVR).Namespace(k.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list backups: %w", err)
	}
	var b strings.Builder
	for _, item := range list.Items {
		cluster, _, _ := unstructured.NestedString(item.Object, "spec", "cluster", "name")
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		stopped, _, _ := unstructured.NestedString(item.Object, "status", "stoppedAt")
		fmt.Fprintf(&b, "%s %s %s\n", cluster, phase, stopped)
	}
	return b.String(), nil
}

// HasCompletedBackup reports whether any Backup of the cluster completed.
func (k KubeAPI) HasCompletedBackup(ctx context.Context) (bool, error) {
	lines, err := k.backupLines(ctx)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(lines, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == k.Cluster && f[1] == "completed" {
			return true, nil
		}
	}
	return false, nil
}

// LatestBackupStart is when the latest completed base backup of the cluster started.
func (k KubeAPI) LatestBackupStart(ctx context.Context) (time.Time, error) {
	list, err := k.Dynamic.Resource(backupsGVR).Namespace(k.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return time.Time{}, fmt.Errorf("list backups: %w", err)
	}
	var b strings.Builder
	for _, item := range list.Items {
		cluster, _, _ := unstructured.NestedString(item.Object, "spec", "cluster", "name")
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		started, _, _ := unstructured.NestedString(item.Object, "status", "startedAt")
		fmt.Fprintf(&b, "%s %s %s\n", cluster, phase, started)
	}
	return latestCompletedStart(b.String(), k.Cluster)
}

// BackupBefore reports whether a completed Backup of the cluster stopped at or before t.
func (k KubeAPI) BackupBefore(ctx context.Context, t time.Time) (bool, error) {
	lines, err := k.backupLines(ctx)
	if err != nil {
		return false, err
	}
	return completedBackupBefore(lines, k.Cluster, t), nil
}

// SQL runs one statement with psql as the superuser, over the pod's local socket.
func (k KubeAPI) SQL(ctx context.Context, pod, database, query string) (string, error) {
	command := []string{"psql", "-U", "postgres", "-d", database, "-At", "-v", "ON_ERROR_STOP=1", "-c", query}
	var stdout, stderr bytes.Buffer
	if err := k.Exec.Exec(ctx, k.Namespace, pod, "postgres", command, nil, &stdout, &stderr); err != nil {
		return "", fmt.Errorf("psql on %s/%s: %w: %s", pod, database, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Apply creates or updates the one CloudNativePG Cluster the manifest holds, by server-side
// apply. Anything else (another kind, another namespace, a second document) is refused
// before a request leaves: the restore account changes one cluster and nothing more.
func (k KubeAPI) Apply(ctx context.Context, manifest []byte) error {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	var objects []*unstructured.Unstructured
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("decode the manifest: %w", err)
		}
		if len(obj.Object) > 0 {
			objects = append(objects, obj)
		}
	}
	if len(objects) != 1 {
		return fmt.Errorf("apply: the manifest holds %d objects, want one Cluster", len(objects))
	}
	obj := objects[0]
	gvk := obj.GroupVersionKind()
	if gvk.Group != clustersGVR.Group || gvk.Kind != "Cluster" {
		return fmt.Errorf("apply: refusing %s %s: only a %s Cluster is applied", gvk.Kind, obj.GetName(), clustersGVR.Group)
	}
	if obj.GetNamespace() != k.Namespace {
		return fmt.Errorf("apply: refusing cluster %s in namespace %q: the restore works in %s", obj.GetName(), obj.GetNamespace(), k.Namespace)
	}
	body, err := json.Marshal(obj.Object)
	if err != nil {
		return fmt.Errorf("encode cluster %s: %w", obj.GetName(), err)
	}
	force := true
	if _, err := k.clusters().Patch(ctx, obj.GetName(), types.ApplyPatchType, body,
		metav1.PatchOptions{FieldManager: fieldManager, Force: &force}); err != nil {
		return fmt.Errorf("apply cluster %s: %w", obj.GetName(), err)
	}
	return nil
}

// Phase is the Cluster's status phase.
func (k KubeAPI) Phase(ctx context.Context, cluster string) (string, error) {
	obj, err := k.clusters().Get(ctx, cluster, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get cluster %s: %w", cluster, err)
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return phase, nil
}

// Delete removes the Cluster and waits until it is gone; the operator removes its pods and
// volume claims with it. Deleting one that does not exist succeeds.
func (k KubeAPI) Delete(ctx context.Context, cluster string) error {
	err := k.clusters().Delete(ctx, cluster, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete cluster %s: %w", cluster, err)
	}
	timeout, poll := k.DeleteTimeout, k.Poll
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	if poll <= 0 {
		poll = 2 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		_, err := k.clusters().Get(ctx, cluster, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("wait for cluster %s to go: %w", cluster, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cluster %s is still there %s after its delete", cluster, timeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for cluster %s to go: %w", cluster, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// Copy streams pg_dump of `from` on fromPod into pg_restore of `to` on toPod, both as the
// superuser over the pods' local sockets. The data passes through this process's memory
// only, never its disk: a customer's data is not left in a file.
func (k KubeAPI) Copy(ctx context.Context, fromPod, from, toPod, to string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	dumpErr := make(chan error, 1)
	go func() {
		var stderr bytes.Buffer
		err := k.Exec.Exec(ctx, k.Namespace, fromPod, "postgres",
			[]string{"pg_dump", "-U", "postgres", "--format=custom", "-d", from}, nil, writer, &stderr)
		if err != nil {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		writer.CloseWithError(err)
		dumpErr <- err
	}()
	var stderr bytes.Buffer
	restoreRaw := k.Exec.Exec(ctx, k.Namespace, toPod, "postgres",
		[]string{"pg_restore", "-U", "postgres", "--exit-on-error", "-d", to}, reader, io.Discard, &stderr)
	var restoreErr error
	if restoreRaw != nil {
		restoreErr = fmt.Errorf("%w: %s", restoreRaw, strings.TrimSpace(stderr.String()))
		// pg_restore stopped reading: end pg_dump rather than leave it blocked on the pipe.
		cancel()
		reader.CloseWithError(restoreErr)
	}
	dErr := <-dumpErr
	// A pg_dump that failed first breaks pg_restore's input, and the restore's error is
	// then the dump's own: name the dump as the cause.
	if dErr != nil && (restoreRaw == nil || errors.Is(restoreRaw, dErr)) {
		return fmt.Errorf("pg_dump %s: %w", from, dErr)
	}
	if restoreErr != nil {
		return fmt.Errorf("pg_restore into %s: %w", to, restoreErr)
	}
	return nil
}

// podExecutor runs commands through the pods/exec subresource: over WebSocket, and over
// SPDY when the API server does not upgrade to WebSocket, as kubectl does.
type podExecutor struct {
	config *rest.Config
	core   rest.Interface
}

func (p podExecutor) Exec(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	req := p.core.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container, Command: command,
			Stdin: stdin != nil, Stdout: stdout != nil, Stderr: stderr != nil,
		}, scheme.ParameterCodec)
	ws, err := remotecommand.NewWebSocketExecutor(p.config, http.MethodGet, req.URL().String())
	if err != nil {
		return fmt.Errorf("exec in %s: websocket executor: %w", pod, err)
	}
	spdy, err := remotecommand.NewSPDYExecutor(p.config, http.MethodPost, req.URL())
	if err != nil {
		return fmt.Errorf("exec in %s: spdy executor: %w", pod, err)
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return fmt.Errorf("exec in %s: %w", pod, err)
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// KubeAPI restores customer databases in the restore Job.
var _ DatabasePlatform = KubeAPI{}
