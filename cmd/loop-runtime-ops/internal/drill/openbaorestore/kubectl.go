// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package openbaorestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Kubectl is the Platform over kubectl and the AWS CLI: the running server, its
// CronJob and the scratch server in Namespace, the bucket through the shell's AWS
// configuration.
type Kubectl struct {
	Context   string
	Namespace string
	// ConfigMap and ConfigKey hold the running server's config (the openbao chart's
	// openbao-config, extraconfig-from-values.hcl).
	ConfigMap, ConfigKey string
	CronJob              string
}

func (k Kubectl) kubectl(ctx context.Context, stdin []byte, args ...string) (string, error) {
	full := []string{"--namespace", k.Namespace}
	if k.Context != "" {
		full = append([]string{"--context", k.Context}, full...)
	}
	return run(ctx, stdin, "kubectl", append(full, args...)...)
}

func run(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		// The arguments can carry a token (bao runs with BAO_TOKEN=...); only the
		// first two words name the command in an error.
		what := name
		if len(args) > 0 {
			what += " " + args[0]
		}
		return strings.TrimSpace(stdout.String()), fmt.Errorf("%s: %w: %s", what, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// ServerConfig reads the running server's config.
func (k Kubectl) ServerConfig(ctx context.Context) (string, error) {
	out, err := k.kubectl(ctx, nil, "get", "configmap", k.ConfigMap, "-o", "json")
	if err != nil {
		return "", err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return "", fmt.Errorf("decode configmap %s: %w", k.ConfigMap, err)
	}
	config, ok := cm.Data[k.ConfigKey]
	if !ok {
		return "", fmt.Errorf("configmap %s has no key %s", k.ConfigMap, k.ConfigKey)
	}
	return config, nil
}

// Bao runs bao in the pod's first container. The running server listens with TLS under
// a certificate for its service name, so the loopback call skips verification; the
// scratch server listens in plain text on loopback.
func (k Kubectl) Bao(ctx context.Context, pod, token string, args ...string) (string, error) {
	full := []string{"exec", pod, "--", "env", "BAO_SKIP_VERIFY=true"}
	if token != "" {
		full = append(full, "BAO_TOKEN="+token)
	}
	full = append(full, "bao")
	return k.kubectl(ctx, nil, append(full, args...)...)
}

// RunSnapshotJob runs the CronJob once and waits for the Job to complete.
func (k Kubectl) RunSnapshotJob(ctx context.Context, job string, timeout time.Duration) error {
	if _, err := k.kubectl(ctx, nil, "create", "job", job, "--from=cronjob/"+k.CronJob); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = k.kubectl(cleanup, nil, "delete", "job", job, "--ignore-not-found", "--wait=true")
	}()
	_, err := k.kubectl(ctx, nil, "wait", "--for=condition=complete", "job/"+job, "--timeout="+timeout.String())
	if err != nil {
		logs, _ := k.kubectl(ctx, nil, "logs", "job/"+job, "--all-containers", "--tail=20")
		return fmt.Errorf("job %s did not complete: %w; logs:\n%s", job, err, logs)
	}
	return nil
}

// bucket is the CronJob's upload destination, read from its own env so the drill and
// the CronJob cannot name different buckets.
func (k Kubectl) bucket(ctx context.Context) (bucket, prefix string, err error) {
	out, err := k.kubectl(ctx, nil, "get", "cronjob", k.CronJob, "-o", "json")
	if err != nil {
		return "", "", err
	}
	return BucketOfCronJob([]byte(out))
}

// BucketOfCronJob returns the bucket and key prefix of the S3_URI of a CronJob's upload
// container.
func BucketOfCronJob(raw []byte) (bucket, prefix string, err error) {
	var cj struct {
		Spec struct {
			JobTemplate struct {
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Name string `json:"name"`
								Env  []struct {
									Name  string `json:"name"`
									Value string `json:"value"`
								} `json:"env"`
							} `json:"containers"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			} `json:"jobTemplate"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &cj); err != nil {
		return "", "", fmt.Errorf("decode the CronJob: %w", err)
	}
	for _, c := range cj.Spec.JobTemplate.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name != "S3_URI" {
				continue
			}
			rest, ok := strings.CutPrefix(e.Value, "s3://")
			if !ok || rest == "" {
				return "", "", fmt.Errorf("S3_URI %q is not an s3:// URI", e.Value)
			}
			bucket, prefix, _ = strings.Cut(rest, "/")
			return bucket, prefix, nil
		}
	}
	return "", "", errors.New("the CronJob has no container with S3_URI")
}

// Snapshots lists the bucket under the CronJob's prefix.
func (k Kubectl) Snapshots(ctx context.Context) ([]Snapshot, error) {
	bucket, prefix, err := k.bucket(ctx)
	if err != nil {
		return nil, err
	}
	out, err := run(ctx, nil, "aws", "s3api", "list-objects-v2", "--bucket", bucket, "--prefix", prefix, "--output", "json")
	if err != nil {
		return nil, err
	}
	return parseListing([]byte(out))
}

func parseListing(raw []byte) ([]Snapshot, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil // an empty bucket: the CLI prints nothing
	}
	var listing struct {
		Contents []struct {
			Key          string `json:"Key"`
			LastModified string `json:"LastModified"`
			Size         int64  `json:"Size"`
		} `json:"Contents"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return nil, fmt.Errorf("decode the bucket listing: %w", err)
	}
	var out []Snapshot
	for _, c := range listing.Contents {
		t, err := time.Parse(time.RFC3339, c.LastModified)
		if err != nil {
			return nil, fmt.Errorf("object %s: LastModified %q: %w", c.Key, c.LastModified, err)
		}
		out = append(out, Snapshot{Key: c.Key, LastModified: t, Size: c.Size})
	}
	return out, nil
}

// CopySnapshot downloads the object and streams it into the pod.
func (k Kubectl) CopySnapshot(ctx context.Context, key, pod, path string) error {
	bucket, _, err := k.bucket(ctx)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "aws", "s3", "cp", "--only-show-errors", "s3://"+bucket+"/"+key, "-")
	var data, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &data, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("download s3://%s/%s: %w: %s", bucket, key, err, strings.TrimSpace(stderr.String()))
	}
	if data.Len() == 0 {
		return fmt.Errorf("s3://%s/%s is empty", bucket, key)
	}
	_, err = k.kubectl(ctx, data.Bytes(), "exec", "-i", pod, "--", "sh", "-c", "cat > "+path)
	return err
}

// copyCheckScript runs in the scratch server on its copy of a snapshot, the file $1. It
// prints the file's size, then opens the archive into a directory beside it and checks
// its SHA256SUMS, as OpenBao does on restore. Its answer is the bytes= and sums= lines;
// the other lines say why the sums failed. busybox in the OpenBao image has every tool.
const copyCheckScript = `f="$1"; d="$1.check"
printf 'bytes=%s\n' "$(wc -c < "$f")"
rm -rf "$d" && mkdir "$d" || exit 1
if tar -xzf "$f" -C "$d" 2>&1 && (cd "$d" && sha256sum -c SHA256SUMS 2>&1); then echo sums=ok; else echo sums=failed; fi
rm -rf "$d"`

// CheckCopy runs copyCheckScript in the pod on the file at path.
func (k Kubectl) CheckCopy(ctx context.Context, pod, path string) (CopyCheck, error) {
	out, err := k.kubectl(ctx, nil, "exec", pod, "--", "sh", "-c", copyCheckScript, "sh", path)
	if err != nil {
		return CopyCheck{}, err
	}
	return parseCopyCheck(out)
}

// parseCopyCheck reads the answer of copyCheckScript. An output without both answer lines
// is an error, never a passing copy.
func parseCopyCheck(out string) (CopyCheck, error) {
	var check CopyCheck
	var haveBytes, haveSums bool
	var detail []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "bytes="):
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "bytes=")), 10, 64)
			if err != nil {
				return CopyCheck{}, fmt.Errorf("the copy check printed %q: %w", line, err)
			}
			check.Bytes, haveBytes = n, true
		case line == "sums=ok":
			check.SumsMatch, haveSums = true, true
		case line == "sums=failed":
			haveSums = true
		case line != "":
			detail = append(detail, line)
		}
	}
	if !haveBytes || !haveSums {
		return CopyCheck{}, fmt.Errorf("the copy check gave no size or no sums: %q", out)
	}
	check.Detail = strings.Join(detail, "; ")
	return check, nil
}

// Apply applies the manifest in the namespace.
func (k Kubectl) Apply(ctx context.Context, manifest []byte) error {
	_, err := k.kubectl(ctx, manifest, "apply", "-f", "-")
	return err
}

// WaitReady waits for the pod to be Ready.
func (k Kubectl) WaitReady(ctx context.Context, pod string, timeout time.Duration) error {
	_, err := k.kubectl(ctx, nil, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout="+timeout.String())
	return err
}

// DeleteScratch removes the scratch server.
func (k Kubectl) DeleteScratch(ctx context.Context) error {
	_, err := k.kubectl(ctx, nil, "delete", "pod/"+ScratchName, "configmap/"+ScratchName, "--ignore-not-found", "--wait=true")
	return err
}

// Image is the image of the pod's first container: the scratch server runs the same
// OpenBao as the server whose snapshot it restores.
func (k Kubectl) Image(ctx context.Context, pod string) (string, error) {
	return k.kubectl(ctx, nil, "get", "pod", pod, "-o", "jsonpath={.spec.containers[0].image}")
}
