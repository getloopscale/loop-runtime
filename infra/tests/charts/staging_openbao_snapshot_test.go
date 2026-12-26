// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// OpenBao keeps every tenant's transit keys, and staging had no snapshot of it (#529).
// The snapshot CronJob runs on the secrets cluster: a bao container saves a Raft
// snapshot, logged in through the `kubernetes` auth mount as role bao-snapshot, and an
// AWS CLI container uploads it to the openbao-backups bucket under the IRSA role
// infra-live's identity/secrets-openbao-snapshot declares. The restore drill
// (loop-runtime-ops drill openbao-restore) reads the bucket from the CronJob's own env.

import (
	"strings"
	"testing"
)

func TestStagingOpenBaoSnapshotsGoToItsBucketUnderItsOwnRole(t *testing.T) {
	rendered := helmfileTemplate(t, "secrets.helmfile.yaml.gotmpl", "staging", "openbao-snapshot-agent",
		"infra/helm/openbao-snapshot-agent", "OPENBAO_AWS_KMS_KEY_ID=arn:aws:kms:us-east-1:000000000000:key/unseal")

	sa := renderedObject(t, rendered, "ServiceAccount", "bao-snapshot")
	if sa == nil {
		t.Fatalf("no ServiceAccount bao-snapshot, the name OpenBao's bao-snapshot role is bound to; rendered:\n%s", rendered)
	}
	if got := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn"); got != "arn:aws:iam::000000000000:role/loop-runtime-staging-secrets-openbao-snapshot" {
		t.Errorf("bao-snapshot role = %v, want infra-live's identity/secrets-openbao-snapshot", got)
	}

	cron := renderedObject(t, rendered, "CronJob", "openbao-snapshot")
	if cron == nil {
		t.Fatalf("no CronJob openbao-snapshot; rendered:\n%s", rendered)
	}
	pod, _ := dig(cron, "spec", "jobTemplate", "spec", "template", "spec").(map[string]any)
	if got := dig(pod, "serviceAccountName"); got != "bao-snapshot" {
		t.Errorf("the snapshot pod runs as %v, want bao-snapshot", got)
	}
	containers := map[string]map[string]any{}
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := pod[key].([]any)
		for _, c := range list {
			if m, ok := c.(map[string]any); ok {
				containers[m["name"].(string)] = m
			}
		}
	}
	snapshot, upload := containers["snapshot"], containers["upload"]
	if snapshot == nil || upload == nil {
		t.Fatalf("the snapshot pod lacks the snapshot or the upload container: %v", containers)
	}
	if img, _ := snapshot["image"].(string); !strings.HasPrefix(img, "quay.io/openbao/openbao:") {
		t.Errorf("snapshot image = %q, want the OpenBao server's image, which carries the bao CLI", img)
	}
	if img, _ := upload["image"].(string); !strings.HasPrefix(img, "public.ecr.aws/aws-cli/aws-cli:") || !strings.Contains(img, "@sha256:") {
		t.Errorf("upload image = %q, want the AWS CLI pinned by digest", img)
	}
	env := func(c map[string]any) map[string]any {
		out := map[string]any{}
		list, _ := c["env"].([]any)
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				out[m["name"].(string)] = m["value"]
			}
		}
		return out
	}
	if got := env(upload)["S3_URI"]; got != "s3://loop-runtime-staging-openbao-backups-000000000000/" {
		t.Errorf("upload S3_URI = %v, want the openbao-backups bucket of infra-live's storage/s3", got)
	}
	if got := env(snapshot)["BAO_AUTH_PATH"]; got != "kubernetes" {
		t.Errorf("snapshot BAO_AUTH_PATH = %v, want kubernetes, the mount the bao-snapshot role lives on", got)
	}
	for name, c := range containers {
		sc, _ := c["securityContext"].(map[string]any)
		if sc["runAsNonRoot"] != true || sc["readOnlyRootFilesystem"] != true {
			t.Errorf("container %s runs without runAsNonRoot and a read-only root filesystem: %v", name, sc)
		}
	}
}

// The restore drill's scratch server (loop-runtime-ops drill openbao-restore) downloads the
// snapshot under test itself, as a ServiceAccount of its own whose role only reads the
// snapshots: infra-live's identity/secrets-openbao-restore-drill (#1691). The vault's own
// openbao ServiceAccount and the CronJob's bao-snapshot, which writes the bucket, stay out of
// the drill.
func TestStagingOpenBaoRestoreDrillDownloadsAsItsOwnReadOnlyRole(t *testing.T) {
	rendered := helmfileTemplate(t, "secrets.helmfile.yaml.gotmpl", "staging", "openbao-snapshot-agent",
		"infra/helm/openbao-snapshot-agent", "OPENBAO_AWS_KMS_KEY_ID=arn:aws:kms:us-east-1:000000000000:key/unseal")

	sa := renderedObject(t, rendered, "ServiceAccount", "openbao-restore-drill")
	if sa == nil {
		t.Fatalf("no ServiceAccount openbao-restore-drill, the one the drill's scratch server runs as; rendered:\n%s", rendered)
	}
	if got := dig(sa, "metadata", "namespace"); got != "secrets-system" {
		t.Errorf("openbao-restore-drill is in %v, want secrets-system, where the drill starts its scratch server", got)
	}
	if got := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn"); got != "arn:aws:iam::000000000000:role/loop-runtime-staging-secrets-openbao-restore-drill" {
		t.Errorf("openbao-restore-drill role = %v, want infra-live's identity/secrets-openbao-restore-drill", got)
	}
}
