// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"testing"
)

// Gitea holds every tenant's GitOps repository on one volume. These tests render what keeps
// that volume restorable on the environments with EBS: an encrypted class, a volume snapshot
// with every backup, and one pod at a time on a disk only one node can attach (#530).
var giteaVolumeEnvironments = map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs}

func TestGiteaRunsOnAnEncryptedEBSVolume(t *testing.T) {
	for env, outputs := range giteaVolumeEnvironments {
		t.Run(env, func(t *testing.T) {
			storage := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "gitea-storage", "infra/helm/gitea-storage", outputs...)
			class := renderedObject(t, storage, "StorageClass", "gitea-encrypted")
			if class == nil {
				t.Fatal("no StorageClass gitea-encrypted")
			}
			if dig(class, "provisioner") != "ebs.csi.aws.com" || dig(class, "parameters", "encrypted") != "true" {
				t.Errorf("the class is not encrypted EBS: %v", class)
			}
			// A volume made before its pod is placed can land in a zone the pod cannot run in.
			if got := dig(class, "volumeBindingMode"); got != "WaitForFirstConsumer" {
				t.Errorf("volumeBindingMode %v, want WaitForFirstConsumer", got)
			}

			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "gitea", outputs...)
			if got := dig(values, "persistence", "storageClass"); got != "gitea-encrypted" {
				t.Errorf("Gitea's claim asks for class %v, want gitea-encrypted", got)
			}
			// A rolling update starts the new pod first, which waits for a disk the old one holds.
			if got := dig(values, "strategy", "type"); got != "Recreate" || dig(values, "strategy", "rollingUpdate") != nil {
				t.Errorf("strategy %v, want Recreate alone", dig(values, "strategy"))
			}
		})
	}
	if got := dig(helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "gitea-storage", preprodOutputs...), "kmsKeyId"); got != "arn:aws:kms:us-east-1:697741969364:alias/loop-runtime-preprod-gitea-volume" {
		t.Errorf("preprod encrypts with %v, want the key infra-live makes for this volume", got)
	}
}

// A claim's class cannot change, and an upgrade that tries fails. An environment whose claim
// exists keeps that claim's class until the cluster is rebuilt.
func TestGiteaKeepsTheClassOfTheClaimItHas(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "gitea",
		append([]string{"LOOP_RUNTIME_GITEA_CLAIM_CLASS=standard"}, stagingOutputs...)...)
	if got := dig(values, "persistence", "storageClass"); got != "standard" {
		t.Errorf("Gitea's claim asks for class %v, want the existing one's", got)
	}
}

func TestVeleroSnapshotsGiteasVolume(t *testing.T) {
	for env, outputs := range giteaVolumeEnvironments {
		t.Run(env, func(t *testing.T) {
			storage := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "gitea-storage", "infra/helm/gitea-storage", outputs...)
			class := renderedObject(t, storage, "VolumeSnapshotClass", "gitea")
			if class == nil {
				t.Fatal("no VolumeSnapshotClass")
			}
			if dig(class, "driver") != "ebs.csi.aws.com" || dig(class, "metadata", "labels", "velero.io/csi-volumesnapshot-class") != "true" {
				t.Errorf("Velero does not pick this class for EBS volumes: %v", class)
			}
			// Deleting the cluster's objects must not delete the snapshots.
			if got := dig(class, "deletionPolicy"); got != "Retain" {
				t.Errorf("deletionPolicy %v, want Retain", got)
			}

			velero := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "velero", outputs...)
			if got := dig(velero, "velero", "configuration", "features"); got != "EnableCSI" {
				t.Errorf("Velero features %v, want EnableCSI", got)
			}
			schedule := dig(velero, "velero", "schedules", "loop-runtime-gitea-backup", "template")
			if dig(schedule, "snapshotVolumes") != true {
				t.Errorf("the Gitea backup takes no volume snapshot: %v", schedule)
			}
			// The backup takes what its selector matches: the claim has to carry the label.
			gitea := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "gitea", outputs...)
			want, _ := dig(schedule, "labelSelector", "matchLabels").(map[string]any)
			if len(want) == 0 {
				t.Fatal("the Gitea backup has no label selector")
			}
			for key, value := range want {
				if got := dig(gitea, "persistence", "labels", key); fmt.Sprint(got) != fmt.Sprint(value) {
					t.Errorf("Gitea's claim has label %s=%v, the backup selects %v", key, got, value)
				}
			}
		})
	}
}

// On real AWS the driver is an EKS add-on. The emulator's clusters take the chart, with the
// role infra-live makes for it, off kind's control plane node, which is no EC2 instance.
func TestOnlyStagingInstallsTheEBSDriverFromItsChart(t *testing.T) {
	if releaseInEnvironment(t, "preprod", "aws-ebs-csi-driver").Installed {
		t.Error("preprod installs the driver twice: the add-on and the chart")
	}
	if !releaseInEnvironment(t, "staging", "aws-ebs-csi-driver").Installed {
		t.Fatal("staging installs no EBS CSI driver")
	}
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "aws-ebs-csi-driver", stagingOutputs...)
	if got := dig(values, "controller", "serviceAccount", "annotations", "eks.amazonaws.com/role-arn"); got != "arn:aws:iam::000000000000:role/loop-runtime-staging-core-ebs-csi" {
		t.Errorf("the driver assumes %v", got)
	}
	terms := asSlice(dig(values, "node", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"))
	if len(terms) != 1 || dig(asSlice(dig(terms[0], "matchExpressions"))[0], "operator") != "DoesNotExist" {
		t.Errorf("the node plugin is not kept off the control plane node: %v", terms)
	}
}
