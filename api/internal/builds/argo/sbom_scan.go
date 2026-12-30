// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	forge "github.com/getloopscale/argo-workflows-go"
	"github.com/getloopscale/argo-workflows-go/model"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// The SBOM of an image is made after its build completed, by a Workflow of its own: the build
// completes once its images are signed, and the SBOM reconciler (internal/builds/sbom) starts
// one scan per image and attempt. A scan reads the image by digest from the tenant's
// repository with a pull credential of that tenant, and writes the CycloneDX SBOM to the
// object store.

const (
	// sbomScanNamespace is where scans run: the namespace builds run in.
	sbomScanNamespace = "argo"
	sbomScanStep      = "scan"
	// labelSBOMImage names the image a scan is of (SBOMScan.ImageKey), labelSBOMAttempt its
	// attempt.
	labelSBOMImage   = "runtime.getloopscale.com/sbom-image"
	labelSBOMAttempt = "runtime.getloopscale.com/sbom-attempt"
	// sbomScanImageGoneExit is the scan's exit code when the registry no longer holds the
	// image: a final answer, where any other failure may be tried again.
	sbomScanImageGoneExit = 3
)

// SBOMScan is one scan of an image.
type SBOMScan struct {
	TenantID   string
	ProjectRef naming.ProjectRef
	AppName    string
	Digest     string // sha256:...
	Attempt    int
	// Repository is the image's repository with its registry host, no tag.
	Repository string
	// RegistryConfig is a Docker config.json with a credential of the tenant that can pull
	// the image.
	RegistryConfig []byte
}

// ImageKey names the image the scan is of, the same for every attempt: a hash of the
// tenant, the project row, the app and the digest, short enough for a label value.
func (s SBOMScan) ImageKey() string {
	sum := sha256.Sum256([]byte(s.TenantID + "\x00" + string(s.ProjectRef) + "\x00" + s.AppName + "\x00" + s.Digest))
	return hex.EncodeToString(sum[:])[:20]
}

// Name is the scan's Workflow name, one per image and attempt and never reused for another.
func (s SBOMScan) Name() string {
	return fmt.Sprintf("loop-runtime-sbom-%s-%d", s.ImageKey(), s.Attempt)
}

// S3Key is where the scan writes the image's SBOM: one object per image.
func (s SBOMScan) S3Key() string {
	return fmt.Sprintf("sbom/%s/%s/%s/%s.cdx.json", s.TenantID, s.ProjectRef, s.AppName, strings.TrimPrefix(s.Digest, "sha256:"))
}

func (s SBOMScan) registrySecretName() string { return sbomScanSecretName(s.Name()) }

func sbomScanSecretName(scan string) string { return scan + "-registry" }

// sbomScanWorkflow is the Workflow of one scan.
func (b *WorkflowBuilder) sbomScanWorkflow(s SBOMScan) (*forge.Workflow, error) {
	if s.TenantID == "" || s.ProjectRef == "" || s.AppName == "" || !strings.HasPrefix(s.Digest, "sha256:") || s.Repository == "" || s.Attempt < 0 {
		return nil, fmt.Errorf("argo: an SBOM scan needs a tenant, a project ref, an app, a sha256 digest and a repository, got %+v", s.withoutCredential())
	}
	store := b.infraParams.objectStore()
	insecureEnv := ""
	if b.infraParams.RegistryInsecure {
		insecureEnv = "export SYFT_REGISTRY_INSECURE_USE_HTTP=true SYFT_REGISTRY_INSECURE_SKIP_TLS_VERIFY=true"
	}
	const local = "/tmp/sbom.cdx.json"
	image := s.Repository + "@" + s.Digest
	// syft reports a missing image with the registry's error code: a distribution registry
	// answers MANIFEST_UNKNOWN both for a digest and for a repository it does not hold
	// (testdata/syft, real syft output), and the registry API spec names NAME_UNKNOWN for a
	// missing repository. The scan exits sbomScanImageGoneExit for those, and 1 for anything
	// else, such as a registry that refuses the connection.
	script := fmt.Sprintf(`set -u
%s
if ! syft scan registry:%s -o %s=%s 2>/tmp/syft.err; then
  cat /tmp/syft.err >&2
  if grep -qE 'MANIFEST_UNKNOWN|NAME_UNKNOWN|manifest unknown' /tmp/syft.err; then
    echo "the registry no longer holds %s" >&2
    exit %d
  fi
  exit 1
fi
set -e
COMPONENT_COUNT=$(python3 -c 'import json,sys; c=json.load(open(sys.argv[1])).get("components"); print(len(c) if isinstance(c, list) else 0)' %s)
aws s3 cp %s s3://%s/%s
printf '%%s' %q > /tmp/sbom-s3-key.txt
printf '%%s' %q > /tmp/sbom-format.txt
printf '%%s' "${COMPONENT_COUNT}" > /tmp/sbom-component-count.txt
`, insecureEnv, image, sbomFormatCDXJSON, local, image, sbomScanImageGoneExit,
		local, local, store.staticAssetsBucket(), s.S3Key(), s.S3Key(), sbomFormatCDXJSON)

	scan := &forge.Script{
		Name:    sbomScanStep,
		Image:   orImage(b.infraParams.SyftImage, imageSyftScanner),
		Command: []string{"sh"},
		Source:  script,
		Outputs: []forge.Parameter{
			{Name: "sbom_s3_key", ValueFrom: &model.ValueFrom{Path: "/tmp/sbom-s3-key.txt"}},
			{Name: "sbom_format", ValueFrom: &model.ValueFrom{Path: "/tmp/sbom-format.txt"}},
			{Name: "sbom_component_count", ValueFrom: &model.ValueFrom{Path: "/tmp/sbom-component-count.txt"}},
		},
		Env: syftEnv(store),
		VolumeMounts: []forge.VolumeBuilder{
			&forge.SecretVolume{BaseVolume: forge.BaseVolume{Name: secretRegistryConfig, MountPath: buildkitRegistryMount, ReadOnly: true}, SecretName: s.registrySecretName()},
		},
		// The same bounds as the build's SBOM step had (syft.go).
		Resources: &forge.ResourceRequirements{
			Requests: forge.ResourceList{CPU: "100m", Memory: "512Mi", EphemeralStorage: BuildKitEphemeralStorageRequest},
			Limits:   forge.ResourceList{CPU: "500m", Memory: "2Gi", EphemeralStorage: BuildKitEphemeralStorageLimit},
		},
		SecurityContext: &model.SecurityContext{
			RunAsUser:    forge.Ptr(rootlessUID),
			RunAsGroup:   forge.Ptr(rootlessUID),
			RunAsNonRoot: forge.Ptr(true),
		},
	}
	return &forge.Workflow{
		Name:               s.Name(),
		Namespace:          sbomScanNamespace,
		Entrypoint:         sbomScanStep,
		ServiceAccountName: serviceAccountName,
		// The reconciler deletes a scan once it recorded the answer. The TTL only bounds a scan
		// nobody reads; one it removes too early is started again under the same name.
		TTLStrategy: &forge.TTLStrategy{SecondsAfterCompletion: forge.Ptr(ttlAfterFailure)},
		PodGC:       &forge.PodGC{Strategy: "OnPodCompletion", DeleteDelayDuration: "5m"},
		Labels: map[string]string{
			labelTenant:      s.TenantID,
			labelSBOMImage:   s.ImageKey(),
			labelSBOMAttempt: strconv.Itoa(s.Attempt),
		},
		Templates: []forge.Templatable{scan},
		Volumes: []forge.VolumeBuilder{
			&forge.SecretVolume{BaseVolume: forge.BaseVolume{Name: secretRegistryConfig}, SecretName: s.registrySecretName()},
		},
		SecurityContext: &model.PodSecurityContext{
			RunAsUser:  forge.Ptr(rootlessUID),
			RunAsGroup: forge.Ptr(rootlessUID),
		},
	}, nil
}

func (s SBOMScan) withoutCredential() SBOMScan {
	s.RegistryConfig = nil
	return s
}

// SBOMScanState is where a scan stands.
type SBOMScanState int

const (
	// SBOMScanAbsent: no Workflow of that name.
	SBOMScanAbsent SBOMScanState = iota
	SBOMScanRunning
	SBOMScanSucceeded
	// SBOMScanImageGone: the registry no longer holds the image.
	SBOMScanImageGone
	// SBOMScanFailed: the scan failed for another reason, which may not happen again.
	SBOMScanFailed
	// SBOMScanStranded: the scan runs without its registry Secret, so its pod waits for a
	// volume that never comes. SubmitSBOMScan deletes the Workflow when the Secret's create
	// fails; this is a scan whose delete failed too.
	SBOMScanStranded
)

// SBOMScanResult is a scan's state and, once it succeeded, what it wrote.
type SBOMScanResult struct {
	State          SBOMScanState
	S3Key          string
	Format         string
	ComponentCount int
	// Message is the failed step's message.
	Message string
}

// SubmitSBOMScan creates the scan's Workflow and its registry Secret, which the Workflow
// owns. A Workflow of that name already there is that scan: nothing is created again.
func (s *WorkflowSubmitter) SubmitSBOMScan(ctx context.Context, scan SBOMScan) error {
	if len(scan.RegistryConfig) == 0 {
		return fmt.Errorf("argo: SBOM scan %s has no registry credential", scan.Name())
	}
	wf, err := s.builder.sbomScanWorkflow(scan)
	if err != nil {
		return err
	}
	object, err := wf.ToDict()
	if err != nil {
		return fmt.Errorf("argo: serialize SBOM scan %s: %w", scan.Name(), err)
	}
	created, err := s.client.Resource(workflowGVR).Namespace(sbomScanNamespace).Create(ctx, &unstructured.Unstructured{Object: object}, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("argo: create SBOM scan %s: %w", scan.Name(), err)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata": map[string]any{
			"name":      scan.registrySecretName(),
			"namespace": sbomScanNamespace,
			"labels":    map[string]any{labelTenant: scan.TenantID, labelSBOMImage: scan.ImageKey()},
		},
		"stringData": map[string]any{"config.json": string(scan.RegistryConfig)},
	}}
	controller := true
	secret.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: created.GetAPIVersion(), Kind: created.GetKind(), Name: created.GetName(), UID: created.GetUID(), Controller: &controller,
	}})
	if _, err := s.client.Resource(secretGVR).Namespace(sbomScanNamespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		writeErr := fmt.Errorf("argo: write the registry secret of SBOM scan %s: %w", scan.Name(), err)
		// Without its Secret the scan's pod would wait for a volume that never comes.
		if delErr := s.DeleteSBOMScan(ctx, scan.Name()); delErr != nil {
			return errors.Join(writeErr, delErr)
		}
		return writeErr
	}
	return nil
}

// SBOMScanResult reads the scan named name.
func (s *WorkflowSubmitter) SBOMScanResult(ctx context.Context, name string) (SBOMScanResult, error) {
	wf, err := s.client.Resource(workflowGVR).Namespace(sbomScanNamespace).Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return SBOMScanResult{State: SBOMScanAbsent}, nil
	}
	if err != nil {
		return SBOMScanResult{}, fmt.Errorf("argo: get SBOM scan %s: %w", name, err)
	}
	result, err := sbomScanResultOf(wf.Object)
	if err != nil || result.State != SBOMScanRunning {
		return result, err
	}
	_, err = s.client.Resource(secretGVR).Namespace(sbomScanNamespace).Get(ctx, sbomScanSecretName(name), metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return SBOMScanResult{State: SBOMScanStranded}, nil
	}
	if err != nil {
		return SBOMScanResult{}, fmt.Errorf("argo: get the registry secret of SBOM scan %s: %w", name, err)
	}
	return result, nil
}

// sbomScanResultOf reads a scan Workflow's state from its status.
func sbomScanResultOf(object map[string]any) (SBOMScanResult, error) {
	status, err := forge.ParseWorkflowStatusFromUnstructured(object)
	if err != nil {
		return SBOMScanResult{}, fmt.Errorf("argo: parse SBOM scan status: %w", err)
	}
	if status == nil || status.FinishedAt == "" {
		return SBOMScanResult{State: SBOMScanRunning}, nil
	}
	if string(status.Phase) == "Succeeded" {
		// The scan's template is the entrypoint: its node is the root node, named after the
		// Workflow, so it is found by its template.
		out := templateOutputs(object, sbomScanStep)
		count, err := strconv.Atoi(out["sbom_component_count"])
		if err != nil || out["sbom_s3_key"] == "" || out["sbom_format"] == "" {
			return SBOMScanResult{State: SBOMScanFailed, Message: fmt.Sprintf("the scan succeeded without its outputs: %v", out)}, nil
		}
		return SBOMScanResult{State: SBOMScanSucceeded, S3Key: out["sbom_s3_key"], Format: out["sbom_format"], ComponentCount: count}, nil
	}
	result := SBOMScanResult{State: SBOMScanFailed, Message: status.Message}
	for _, node := range status.Nodes {
		if node.Type != "Pod" {
			continue
		}
		if node.Message != "" {
			result.Message = node.Message
		}
		if node.Outputs != nil && node.Outputs.ExitCode == strconv.Itoa(sbomScanImageGoneExit) {
			result.State = SBOMScanImageGone
		}
	}
	return result, nil
}

// DeleteSBOMScan deletes the scan named name, and its Secret with it. A scan already gone is
// no error.
func (s *WorkflowSubmitter) DeleteSBOMScan(ctx context.Context, name string) error {
	err := s.client.Resource(workflowGVR).Namespace(sbomScanNamespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("argo: delete SBOM scan %s: %w", name, err)
	}
	return nil
}

// SBOMScans lists the scans there are: each Workflow's name, the image it is of
// (SBOMScan.ImageKey) and its attempt.
func (s *WorkflowSubmitter) SBOMScans(ctx context.Context) ([]SBOMScanRef, error) {
	list, err := s.client.Resource(workflowGVR).Namespace(sbomScanNamespace).List(ctx, metav1.ListOptions{LabelSelector: labelSBOMImage})
	if err != nil {
		return nil, fmt.Errorf("argo: list SBOM scans: %w", err)
	}
	refs := make([]SBOMScanRef, 0, len(list.Items))
	for _, item := range list.Items {
		attempt, err := strconv.Atoi(item.GetLabels()[labelSBOMAttempt])
		if err != nil {
			return nil, fmt.Errorf("argo: SBOM scan %s has attempt label %q: %w", item.GetName(), item.GetLabels()[labelSBOMAttempt], err)
		}
		refs = append(refs, SBOMScanRef{Name: item.GetName(), ImageKey: item.GetLabels()[labelSBOMImage], Attempt: attempt})
	}
	return refs, nil
}

// SBOMScanRef names a scan Workflow.
type SBOMScanRef struct {
	Name     string
	ImageKey string
	Attempt  int
}
