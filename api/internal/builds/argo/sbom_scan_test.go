// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testSBOMScan(attempt int) SBOMScan {
	return SBOMScan{
		TenantID: "tn-acme", ProjectRef: "proj-0a1b2c3d", AppName: "api",
		Digest: "sha256:" + strings.Repeat("ab", 32), Attempt: attempt,
		Repository:     "registry.test/loop-runtime-tenants/tn-acme/proj-0a1b2c3d/api",
		RegistryConfig: []byte(`{"auths":{"registry.test":{"auth":"QVdTOnBhc3M="}}}`),
	}
}

// fakeScanCluster is a build cluster that gives every created object a UID.
func fakeScanCluster(t *testing.T) (*WorkflowSubmitter, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{WorkflowGVR: "WorkflowList", secretGVRForTest: "SecretList"})
	client.PrependReactor("create", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).SetUID("scan-uid")
		return false, nil, nil
	})
	return &WorkflowSubmitter{client: client, builder: NewWorkflowBuilder(testInfraParams())}, client
}

// Each attempt at an image is a Workflow of its own name, and the name, the image label and
// the object the SBOM goes to depend only on the image: two attempts share the image key
// and the S3 key, and another digest gets other ones.
func TestAnSBOMScanIsNamedByItsImageAndAttempt(t *testing.T) {
	first, second := testSBOMScan(0), testSBOMScan(1)
	if first.Name() == second.Name() || first.ImageKey() != second.ImageKey() || first.S3Key() != second.S3Key() {
		t.Errorf("attempts 0 and 1: names %q %q, image keys %q %q, S3 keys %q %q", first.Name(), second.Name(), first.ImageKey(), second.ImageKey(), first.S3Key(), second.S3Key())
	}
	other := testSBOMScan(0)
	other.Digest = "sha256:" + strings.Repeat("cd", 32)
	if other.ImageKey() == first.ImageKey() || other.S3Key() == first.S3Key() {
		t.Errorf("two digests share image key %q or S3 key %q", first.ImageKey(), first.S3Key())
	}
	otherTenant := testSBOMScan(0)
	otherTenant.TenantID = "tn-other"
	if otherTenant.ImageKey() == first.ImageKey() {
		t.Errorf("two tenants share image key %q", first.ImageKey())
	}
	if n := len(first.Name()); n > 63 {
		t.Errorf("scan name %q is %d characters, over a Kubernetes name's 63", first.Name(), n)
	}
}

// Submitting writes the scan's Workflow, which scans the image by digest, and its registry
// Secret owned by it; submitting the same scan again creates nothing new.
func TestSubmittingAnSBOMScanWritesItsWorkflowAndItsOwnSecretOnce(t *testing.T) {
	s, client := fakeScanCluster(t)
	scan := testSBOMScan(2)
	ctx := context.Background()
	if err := s.SubmitSBOMScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	wf, err := client.Resource(WorkflowGVR).Namespace("argo").Get(ctx, scan.Name(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no scan Workflow %s: %v", scan.Name(), err)
	}
	if got := wf.GetLabels(); got[labelSBOMImage] != scan.ImageKey() || got[labelSBOMAttempt] != "2" || got[labelTenant] != "tn-acme" {
		t.Errorf("scan labels = %v", got)
	}
	templates, _, _ := unstructured.NestedSlice(wf.Object, "spec", "templates")
	if len(templates) != 1 {
		t.Fatalf("scan has %d templates, want 1", len(templates))
	}
	source, _, _ := unstructured.NestedString(templates[0].(map[string]any), "script", "source")
	if !strings.Contains(source, "registry:"+scan.Repository+"@"+scan.Digest) || !strings.Contains(source, scan.S3Key()) {
		t.Errorf("the scan does not read %s@%s or write %s:\n%s", scan.Repository, scan.Digest, scan.S3Key(), source)
	}
	if _, found, _ := unstructured.NestedSlice(wf.Object, "spec", "volumeClaimTemplates"); found {
		t.Error("the scan asks for a workspace volume; it reads only the registry")
	}
	secret, err := client.Resource(secretGVRForTest).Namespace("argo").Get(ctx, scan.registrySecretName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no registry Secret for the scan: %v", err)
	}
	if owners := secret.GetOwnerReferences(); len(owners) != 1 || owners[0].Name != scan.Name() || owners[0].UID != "scan-uid" {
		t.Errorf("the Secret's owners = %+v, want the scan Workflow", owners)
	}
	if err := s.SubmitSBOMScan(ctx, scan); err != nil {
		t.Errorf("submitting the same scan again: %v", err)
	}
	refs, err := s.SBOMScans(ctx)
	if err != nil || len(refs) != 1 || refs[0] != (SBOMScanRef{Name: scan.Name(), ImageKey: scan.ImageKey(), Attempt: 2}) {
		t.Errorf("SBOMScans = %+v, %v", refs, err)
	}
	if err := s.DeleteSBOMScan(ctx, scan.Name()); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSBOMScan(ctx, scan.Name()); err != nil {
		t.Errorf("deleting a scan already gone: %v", err)
	}
	if r, err := s.SBOMScanResult(ctx, scan.Name()); err != nil || r.State != SBOMScanAbsent {
		t.Errorf("a deleted scan reads %+v, %v; want absent", r, err)
	}
}

// A scan's state comes from its Workflow: running until it finished, its outputs once it
// succeeded, image gone when the scan exited 3, and failed otherwise.
func TestAnSBOMScanResultReadsTheWorkflowsEnd(t *testing.T) {
	pod := func(phase, exit string) map[string]any {
		// The root node, named after the Workflow, as Argo names it.
		return map[string]any{"type": "Pod", "displayName": "loop-runtime-sbom-k-0", "templateName": sbomScanStep,
			"phase": phase, "message": "exit " + exit,
			"outputs": map[string]any{"exitCode": exit, "parameters": []any{
				map[string]any{"name": "sbom_s3_key", "value": "sbom/k.cdx.json"},
				map[string]any{"name": "sbom_format", "value": "cyclonedx-json"},
				map[string]any{"name": "sbom_component_count", "value": "42"},
			}}}
	}
	wf := func(phase, finished string, node map[string]any) map[string]any {
		status := map[string]any{"phase": phase}
		if finished != "" {
			status["finishedAt"] = finished
		}
		if node != nil {
			status["nodes"] = map[string]any{"loop-runtime-sbom-k-0": node}
		}
		return map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "status": status}
	}
	for name, tc := range map[string]struct {
		object map[string]any
		want   SBOMScanResult
	}{
		"running":    {wf("Running", "", nil), SBOMScanResult{State: SBOMScanRunning}},
		"succeeded":  {wf("Succeeded", "2026-12-29T16:00:00Z", pod("Succeeded", "0")), SBOMScanResult{State: SBOMScanSucceeded, S3Key: "sbom/k.cdx.json", Format: "cyclonedx-json", ComponentCount: 42}},
		"image gone": {wf("Failed", "2026-12-29T16:00:00Z", pod("Failed", "3")), SBOMScanResult{State: SBOMScanImageGone, Message: "exit 3"}},
		"failed":     {wf("Failed", "2026-12-29T16:00:00Z", pod("Failed", "1")), SBOMScanResult{State: SBOMScanFailed, Message: "exit 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := sbomScanResultOf(tc.object)
			if err != nil || got != tc.want {
				t.Errorf("result = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// The scan's script exits 3 when the registry says the image is not there, 1 when the scan
// fails otherwise, and writes its three outputs when it succeeds. It runs here with stand-ins
// for syft and aws. The stand-in for a failed scan prints what syft really printed:
// testdata/syft holds the stderr of syft v1.57.2 (anchore/syft@1a72047f, the commit the
// scanner image builds) scanning a distribution v3.0.0 registry for a digest it does not
// hold, in a repository it holds and in one it does not, and scanning a registry that
// refuses the connection.
func TestTheSBOMScanScriptTellsAMissingImageFromAFailedScan(t *testing.T) {
	wf, err := NewWorkflowBuilder(testInfraParams()).sbomScanWorkflow(testSBOMScan(0))
	if err != nil {
		t.Fatal(err)
	}
	object, err := wf.ToDict()
	if err != nil {
		t.Fatal(err)
	}
	templates, _, _ := unstructured.NestedSlice(object, "spec", "templates")
	source, _, _ := unstructured.NestedString(templates[0].(map[string]any), "script", "source")
	for name, tc := range map[string]struct {
		syft string
		exit int
	}{
		"digest gone":     {syftPrinting(t, "missing-digest"), 3},
		"repository gone": {syftPrinting(t, "missing-repository"), 3},
		"unreachable":     {syftPrinting(t, "unreachable"), 1},
		"scanned":         {`for a; do case "$a" in cyclonedx-json=*) echo '{"components":[{},{}]}' > "${a#cyclonedx-json=}";; esac; done`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			bin, tmp := t.TempDir(), t.TempDir()
			for tool, body := range map[string]string{"syft": tc.syft, "aws": "exit 0"} {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.ReplaceAll(source, "/tmp/", tmp+"/")
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			code := 0
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tc.exit {
				t.Fatalf("the scan exited %d, want %d:\n%s", code, tc.exit, out)
			}
			if tc.exit == 0 {
				count, _ := os.ReadFile(filepath.Join(tmp, "sbom-component-count.txt"))
				key, _ := os.ReadFile(filepath.Join(tmp, "sbom-s3-key.txt"))
				if string(count) != "2" || string(key) != testSBOMScan(0).S3Key() {
					t.Errorf("outputs: count %q, key %q", count, key)
				}
			}
		})
	}
}

// A scan whose Secret was never written (the Secret's create failed, and so did the delete of
// the Workflow after it) would wait for its volume forever: it reads as stranded, for the
// reconciler to delete and submit again.
func TestAScanWithoutItsSecretIsStranded(t *testing.T) {
	s, client := fakeScanCluster(t)
	scan := testSBOMScan(0)
	ctx := context.Background()
	if err := s.SubmitSBOMScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	if r, err := s.SBOMScanResult(ctx, scan.Name()); err != nil || r.State != SBOMScanRunning {
		t.Fatalf("a scan with its Secret reads %+v, %v; want running", r, err)
	}
	if err := client.Resource(secretGVRForTest).Namespace("argo").Delete(ctx, scan.registrySecretName(), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if r, err := s.SBOMScanResult(ctx, scan.Name()); err != nil || r.State != SBOMScanStranded {
		t.Errorf("a scan without its Secret reads %+v, %v; want stranded", r, err)
	}
}

// syftPrinting is a stand-in for syft that prints the real stderr of testdata/syft/<name>.stderr
// and fails as syft did (exit 1).
func syftPrinting(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", "syft", name+".stderr"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("cat '%s' >&2; exit 1", path)
}

// Argo names the one node of a scan after the Workflow, not after its template: the scan's
// template is the Workflow's entrypoint, so its Pod node is the root node, whose displayName
// is the Workflow's name. testdata/workflows/sbom-scan-succeeded.json has the shape Argo
// v4.0.3 gives a finished scan on staging's build cluster. The node's fields and naming are
// those of the root and Pod nodes of build workflow loop-runtime-build-build-bfb1725ed50dd640
// (2026-12-30), and the controller logged the same name for the scan's node ("letting display
// name to be nodeName"). The output values are made up.
func TestAnSBOMScanReadsItsOutputsFromTheNodeArgoGivesIt(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "workflows", "sbom-scan-succeeded.json"))
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	got, err := sbomScanResultOf(object)
	want := SBOMScanResult{State: SBOMScanSucceeded, S3Key: "sbom/tn-9cae52429de3830b/e1441139b5465088cccd.cdx.json",
		Format: "cyclonedx-json", ComponentCount: 57}
	if err != nil || got != want {
		t.Errorf("result = %+v, %v; want %+v", got, err, want)
	}
}
