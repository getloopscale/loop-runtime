// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
	"github.com/getloopscale/loop-runtime/operators/operatortest"
)

// registryWriterRule is the message of the ClusterCredential rule that a cell delivering by
// operator names its registry writer.
const registryWriterRule = "a cell that delivers by operator names its registry writer's kubeconfig in spec.registryWriter.secretRef"

var (
	currentCredentialCRD       = filepath.Join("..", "..", "config", "crd", "bases", "runtime.getloopscale.com_clustercredentials.yaml")
	generationTwoCredentialCRD = filepath.Join("testdata", "clustercredentials-schema-generation-2.yaml")
)

// credentialCluster starts an API server with the ClusterCredential CRD of path and returns an
// admin client and the platform namespace created in it.
// repositoryFile is the path of a file of the repository, or of its mutated copy when a
// mutant changes it: a CRD is read by the API server envtest starts, not through the Go
// overlay, so a mutant reaches it only here.
func repositoryFile(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	files, err := mutationtest.MutatedFiles()
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := files[abs]; ok {
		return m
	}
	return path
}

func credentialCluster(t *testing.T, crdPath string) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatalf("loop-runtime scheme: %v", err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("apiextensions scheme: %v", err)
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{crdPath},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: operatortest.BinaryAssetsDirectory(),
	}
	cfg, err := envtestguard.Start(testEnv)
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("envtest stop: %v", err)
		}
	})
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("admin client: %v", err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: constants.NamespacePlatformSystem}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatalf("create namespace %s: %v", ns.Name, err)
	}
	return admin
}

// credential is the ClusterCredential of cell, delivering as delivery ("" leaves the field
// out), with a registry writer when writer is true.
func credential(cell string, delivery loopruntimev1.CellDelivery, writer bool) *loopruntimev1.ClusterCredential {
	ns := constants.NamespacePlatformSystem
	cc := &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: cell, Namespace: ns},
		Spec: loopruntimev1.ClusterCredentialSpec{
			ClusterName: "loop-runtime-" + cell,
			APIServer:   "https://127.0.0.1:6443",
			CellID:      cell,
			SecretRef:   loopruntimev1.SecretReference{Name: cell + "-kubeconfig", Namespace: ns},
			Scope:       loopruntimev1.CredentialScope{Operators: true},
			Delivery:    delivery,
		},
	}
	if writer {
		cc.Spec.RegistryWriter = &loopruntimev1.ClusterRegistryWriter{
			SecretRef: loopruntimev1.SecretReference{Name: cell + "-registry-writer-kubeconfig", Namespace: ns},
		}
	}
	return cc
}

func expectRegistryWriterRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), registryWriterRule) {
		t.Errorf("%s: %v, want it refused as invalid with %q", what, err, registryWriterRule)
	}
}

// TestOperatorCellCredentialNamesItsRegistryWriter: a cell that delivers by operator is
// reached as its registry writer, so its credential cannot leave the writer out, at creation
// or later; a GitOps cell needs none.
func TestOperatorCellCredentialNamesItsRegistryWriter(t *testing.T) {
	admin := credentialCluster(t, repositoryFile(t, currentCredentialCRD))
	ctx := context.Background()

	expectRegistryWriterRefusal(t, "an Operator cell's credential without a registry writer",
		admin.Create(ctx, credential("cell-1", loopruntimev1.CellDeliveryOperator, false)))

	withWriter := credential("cell-1", loopruntimev1.CellDeliveryOperator, true)
	if err := admin.Create(ctx, withWriter); err != nil {
		t.Fatalf("an Operator cell's credential with a registry writer: %v", err)
	}
	for _, cc := range []*loopruntimev1.ClusterCredential{
		credential("cell-0", loopruntimev1.CellDeliveryGitOps, false),
		credential("cell-2", "", false),
	} {
		if err := admin.Create(ctx, cc); err != nil {
			t.Errorf("a GitOps cell's credential %s without a registry writer: %v", cc.Name, err)
		}
	}

	withWriter.Spec.RegistryWriter = nil
	expectRegistryWriterRefusal(t, "an update that takes the registry writer from an Operator cell's credential",
		admin.Update(ctx, withWriter))

	moved := credential("cell-0", loopruntimev1.CellDeliveryGitOps, false)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(moved), moved); err != nil {
		t.Fatal(err)
	}
	moved.Spec.Delivery = loopruntimev1.CellDeliveryOperator
	expectRegistryWriterRefusal(t, "an update that moves a GitOps cell to Operator without a registry writer",
		admin.Update(ctx, moved))
}

// TestCredentialsOfTheSecondSchemaGenerationStayValidUnderTheThird: the clusters hold
// credentials written under schema generation 2, which had no registry writer. Once the CRD is
// at generation 3, a GitOps credential of generation 2 reads and updates as before, with no
// migration; only an Operator cell needs the new field.
func TestCredentialsOfTheSecondSchemaGenerationStayValidUnderTheThird(t *testing.T) {
	admin := credentialCluster(t, generationTwoCredentialCRD)
	ctx := context.Background()
	old := []*loopruntimev1.ClusterCredential{
		credential("cell-0", loopruntimev1.CellDeliveryGitOps, false),
		credential("cell-2", "", false),
	}
	for _, cc := range old {
		if err := admin.Create(ctx, cc); err != nil {
			t.Fatalf("create %s under generation 2: %v", cc.Name, err)
		}
	}

	upgradeCredentialCRD(ctx, t, admin)

	for _, cc := range old {
		got := &loopruntimev1.ClusterCredential{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(cc), got); err != nil {
			t.Fatalf("read %s under generation 3: %v", cc.Name, err)
		}
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		got.Labels["runtime.getloopscale.com/cell"] = got.Spec.CellID
		shard := int32(1)
		got.Spec.ArgoCDShard = &shard
		if err := admin.Update(ctx, got); err != nil {
			t.Errorf("update %s, written under generation 2, under generation 3: %v", cc.Name, err)
		}
	}
}

// upgradeCredentialCRD replaces the ClusterCredential CRD with the one of this commit and waits
// until the API server enforces it: an Operator credential without a registry writer, which
// generation 2 accepts, is refused.
func upgradeCredentialCRD(ctx context.Context, t *testing.T, admin client.Client) {
	t.Helper()
	raw, err := os.ReadFile(repositoryFile(t, currentCredentialCRD))
	if err != nil {
		t.Fatal(err)
	}
	var want apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &want); err != nil {
		t.Fatalf("%s: %v", currentCredentialCRD, err)
	}
	live := &apiextensionsv1.CustomResourceDefinition{}
	if err := admin.Get(ctx, client.ObjectKey{Name: want.Name}, live); err != nil {
		t.Fatal(err)
	}
	live.Annotations = want.Annotations
	live.Spec = want.Spec
	if err := admin.Update(ctx, live); err != nil {
		t.Fatalf("upgrade the ClusterCredential CRD to generation 3: %v", err)
	}
	probe := credential("cell-probe", loopruntimev1.CellDeliveryOperator, false)
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := admin.Create(ctx, probe, client.DryRunAll)
		if apierrors.IsInvalid(err) && strings.Contains(err.Error(), registryWriterRule) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server still admits an Operator credential without a registry writer 30s after the upgrade: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
