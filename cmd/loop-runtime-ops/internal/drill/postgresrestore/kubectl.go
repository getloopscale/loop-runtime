// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/shellrun"
)

// ErrNotBackedUp: the cluster is not configured to archive through the plugin, so there
// is nothing for a drill to recover from.
var ErrNotBackedUp = errors.New("cluster has no backup configured")

// Kubectl is the Platform over kubectl: the cluster, its backups and psql in its pods.
type Kubectl struct {
	Runner    shellrun.Runner
	Context   string
	Namespace string
	Cluster   string
}

func (k Kubectl) run(ctx context.Context, args ...string) (string, error) {
	full := []string{"--namespace", k.Namespace}
	if k.Context != "" {
		full = append([]string{"--context", k.Context}, full...)
	}
	full = append(full, args...)
	res, err := k.Runner.Run(ctx, "kubectl", full)
	if err != nil {
		return "", fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	if !res.IsSuccess() {
		return "", fmt.Errorf("kubectl %s: exit %d: %s", strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout), nil
}

type clusterObject struct {
	Spec struct {
		ImageName string `json:"imageName"`
		Storage   struct {
			Size         string `json:"size"`
			StorageClass string `json:"storageClass"`
		} `json:"storage"`
		Plugins []struct {
			Name       string            `json:"name"`
			Parameters map[string]string `json:"parameters"`
		} `json:"plugins"`
		ServiceAccountTemplate struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"serviceAccountTemplate"`
	} `json:"spec"`
	Status struct {
		CurrentPrimary string `json:"currentPrimary"`
	} `json:"status"`
}

// Source reads the running cluster.
func (k Kubectl) Source(ctx context.Context) (Source, error) {
	out, err := k.run(ctx, "get", "clusters.postgresql.cnpg.io", k.Cluster, "-o", "json")
	if err != nil {
		return Source{}, err
	}
	return sourceFromJSON(k.Cluster, k.Namespace, []byte(out))
}

func sourceFromJSON(name, namespace string, raw []byte) (Source, error) {
	var c clusterObject
	if err := json.Unmarshal(raw, &c); err != nil {
		return Source{}, fmt.Errorf("decode cluster %s: %w", name, err)
	}
	src := Source{
		Name: name, Namespace: namespace,
		Image:       c.Spec.ImageName,
		StorageSize: c.Spec.Storage.Size, StorageClass: c.Spec.Storage.StorageClass,
		RoleARN: c.Spec.ServiceAccountTemplate.Metadata.Annotations["eks.amazonaws.com/role-arn"],
		Primary: c.Status.CurrentPrimary,
	}
	for _, p := range c.Spec.Plugins {
		if p.Name == pluginName {
			src.ObjectStore = p.Parameters["barmanObjectName"]
			src.ServerName = p.Parameters["serverName"]
		}
	}
	if src.ObjectStore == "" {
		return Source{}, fmt.Errorf("%w: cluster %s has no %s plugin", ErrNotBackedUp, name, pluginName)
	}
	if src.ServerName == "" {
		src.ServerName = name
	}
	if src.Primary == "" {
		return Source{}, fmt.Errorf("cluster %s reports no current primary", name)
	}
	return src, nil
}

// HasCompletedBackup reports whether any Backup of the cluster completed.
func (k Kubectl) HasCompletedBackup(ctx context.Context) (bool, error) {
	out, err := k.run(ctx, "get", "backups.postgresql.cnpg.io", "-o",
		`jsonpath={range .items[*]}{.spec.cluster.name}={.status.phase}{"\n"}{end}`)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		if line == k.Cluster+"=completed" {
			return true, nil
		}
	}
	return false, nil
}

// SQL runs one statement with psql as the superuser, over the pod's local socket.
func (k Kubectl) SQL(ctx context.Context, pod, database, query string) (string, error) {
	return k.run(ctx, "exec", pod, "-c", "postgres", "--",
		"psql", "-U", "postgres", "-d", database, "-At", "-v", "ON_ERROR_STOP=1", "-c", query)
}

// Apply creates or updates the objects of a manifest.
func (k Kubectl) Apply(ctx context.Context, manifest []byte) error {
	f, err := os.CreateTemp("", "restore-drill-*.yaml")
	if err != nil {
		return fmt.Errorf("write the manifest: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(manifest); err != nil {
		return fmt.Errorf("write the manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write the manifest: %w", err)
	}
	_, err = k.run(ctx, "apply", "-f", f.Name())
	return err
}

// Phase is the Cluster's status phase.
func (k Kubectl) Phase(ctx context.Context, cluster string) (string, error) {
	return k.run(ctx, "get", "clusters.postgresql.cnpg.io", cluster, "-o", "jsonpath={.status.phase}")
}

// Delete removes the Cluster; the operator removes its pods and volume claims with it.
func (k Kubectl) Delete(ctx context.Context, cluster string) error {
	_, err := k.run(ctx, "delete", "clusters.postgresql.cnpg.io", cluster,
		"--ignore-not-found", "--wait=true", "--timeout=180s")
	return err
}

// BackupBefore reports whether a completed Backup of the cluster stopped at or before t.
func (k Kubectl) BackupBefore(ctx context.Context, t time.Time) (bool, error) {
	out, err := k.run(ctx, "get", "backups.postgresql.cnpg.io", "-o",
		`jsonpath={range .items[*]}{.spec.cluster.name} {.status.phase} {.status.stoppedAt}{"\n"}{end}`)
	if err != nil {
		return false, err
	}
	return completedBackupBefore(out, k.Cluster, t), nil
}

// LatestBackupStart is when the latest completed base backup of the cluster started.
func (k Kubectl) LatestBackupStart(ctx context.Context) (time.Time, error) {
	out, err := k.run(ctx, "get", "backups.postgresql.cnpg.io", "-o",
		`jsonpath={range .items[*]}{.spec.cluster.name} {.status.phase} {.status.startedAt}{"\n"}{end}`)
	if err != nil {
		return time.Time{}, err
	}
	return latestCompletedStart(out, k.Cluster)
}

// latestCompletedStart reads "<cluster> <phase> <startedAt>" lines and returns the latest
// start of a completed backup of the cluster.
func latestCompletedStart(lines, cluster string) (time.Time, error) {
	var latest time.Time
	for _, line := range strings.Split(lines, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != cluster || f[1] != "completed" {
			continue
		}
		started, err := time.Parse(time.RFC3339, f[2])
		if err != nil {
			return time.Time{}, fmt.Errorf("backup of %s started at %q: %w", cluster, f[2], err)
		}
		if started.After(latest) {
			latest = started
		}
	}
	if latest.IsZero() {
		return time.Time{}, fmt.Errorf("%w for cluster %s", ErrNoBackup, cluster)
	}
	return latest, nil
}

// completedBackupBefore reads "<cluster> <phase> <stoppedAt>" lines.
func completedBackupBefore(lines, cluster string, t time.Time) bool {
	for _, line := range strings.Split(lines, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != cluster || f[1] != "completed" {
			continue
		}
		stopped, err := time.Parse(time.RFC3339, f[2])
		if err == nil && !stopped.After(t) {
			return true
		}
	}
	return false
}

// Copy streams pg_dump of `from` on fromPod into pg_restore of `to` on toPod, both as the
// superuser over the pods' local sockets. The data passes through this process's memory
// only, never its disk: a customer's data is not left in a file.
func (k Kubectl) Copy(ctx context.Context, fromPod, from, toPod, to string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	dumpErr := make(chan error, 1)
	go func() {
		err := k.stream(ctx, nil, writer, "exec", fromPod, "-c", "postgres", "--",
			"pg_dump", "-U", "postgres", "--format=custom", "-d", from)
		writer.CloseWithError(err)
		dumpErr <- err
	}()
	restoreErr := k.stream(ctx, reader, io.Discard, "exec", "-i", toPod, "-c", "postgres", "--",
		"pg_restore", "-U", "postgres", "--exit-on-error", "-d", to)
	if restoreErr != nil {
		// pg_restore stopped reading: end pg_dump rather than leave it blocked on the pipe.
		cancel()
		reader.CloseWithError(restoreErr)
	}
	if err := <-dumpErr; err != nil && restoreErr == nil {
		return fmt.Errorf("pg_dump %s: %w", from, err)
	}
	if restoreErr != nil {
		return fmt.Errorf("pg_restore into %s: %w", to, restoreErr)
	}
	return nil
}

// stream runs kubectl with stdin and stdout attached, for data too large or too binary
// for the Runner's captured output.
func (k Kubectl) stream(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	full := []string{"--namespace", k.Namespace}
	if k.Context != "" {
		full = append([]string{"--context", k.Context}, full...)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Kubectl restores customer databases as well as running the drill.
var _ DatabasePlatform = Kubectl{}
