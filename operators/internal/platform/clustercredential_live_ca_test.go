// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// fixedCAFetcher returns ca, or err when it is set.
type fixedCAFetcher struct {
	ca  []byte
	err error
}

func (f *fixedCAFetcher) FetchClusterCA(context.Context, *rest.Config) ([]byte, error) {
	return f.ca, f.err
}

// kubeconfigWithCA is a kubeconfig with a bearer token whose cluster CA is snapshot.
func kubeconfigWithCA(t *testing.T, snapshot string) []byte {
	t.Helper()
	kc := clientcmdapi.NewConfig()
	kc.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://cell.test:6443", CertificateAuthorityData: []byte(snapshot)}
	kc.AuthInfos["u"] = &clientcmdapi.AuthInfo{Token: "token"}
	kc.Contexts["c"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	kc.CurrentContext = "c"
	data, err := clientcmd.Write(*kc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// argoCDSecretCA is the CA the Argo CD cluster Secret of cr holds.
func argoCDSecretCA(t *testing.T, c ctrlclient.Client, cr *loopruntimev1.ClusterCredential) string {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "argocd", Name: constants.ArgoCDClusterSecretName(cr.Spec.ClusterName)}, &s); err != nil {
		t.Fatal(err)
	}
	var cfg argoCDClusterConfig
	if err := json.Unmarshal(s.Data["config"], &cfg); err != nil {
		t.Fatal(err)
	}
	ca, err := base64.StdEncoding.DecodeString(cfg.TLSClientConfig.CAData)
	if err != nil {
		t.Fatal(err)
	}
	return string(ca)
}

func liveCAFixture(t *testing.T) (*ClusterCredentialReconciler, *fixedCAFetcher, ctrlclient.Client, *loopruntimev1.ClusterCredential) {
	c := fake.NewClientBuilder().WithScheme(bootstrapScheme(t)).Build()
	fetcher := &fixedCAFetcher{}
	r := &ClusterCredentialReconciler{Client: c, ArgoCDNamespace: "argocd", CAFetcher: fetcher}
	cr := &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-1", Namespace: "loop-runtime-system"},
		Spec:       loopruntimev1.ClusterCredentialSpec{ClusterName: "loop-runtime-cell-1", APIServer: "https://cell.test:6443", Scope: loopruntimev1.CredentialScope{ArgoCD: true}},
	}
	return r, fetcher, c, cr
}

// The live CA exists because the kubeconfig's CA goes stale when the cell rotates its CA. A
// fetch that fails once, on a timeout or a refused read, must not put that snapshot back over
// the live CA fetched for the same kubeconfig: Argo CD would lose the cell until the next
// fetch that works.
func TestFailedCAFetchKeepsTheLiveCAOfTheSameKubeconfig(t *testing.T) {
	r, fetcher, c, cr := liveCAFixture(t)
	kubeconfig := kubeconfigWithCA(t, "stale snapshot CA")

	fetcher.ca = []byte("live CA")
	if err := r.reconcileArgoCDClusterSecret(context.Background(), cr, kubeconfig); err != nil {
		t.Fatal(err)
	}
	if got := argoCDSecretCA(t, c, cr); got != "live CA" {
		t.Fatalf("after a fetch that works the Secret holds %q, want the live CA", got)
	}

	fetcher.ca, fetcher.err = nil, errors.New("kube-root-ca fetcher: get configmap: Unauthorized")
	if err := r.reconcileArgoCDClusterSecret(context.Background(), cr, kubeconfig); err != nil {
		t.Fatal(err)
	}
	if got := argoCDSecretCA(t, c, cr); got != "live CA" {
		t.Fatalf("a failed fetch replaced the live CA with %q", got)
	}
}

// A new kubeconfig is newer than a CA fetched for the one before it: when the fetch fails, the
// new kubeconfig's CA is the one written.
func TestFailedCAFetchUsesANewKubeconfigOverAnOlderLiveCA(t *testing.T) {
	r, fetcher, c, cr := liveCAFixture(t)

	fetcher.ca = []byte("live CA")
	if err := r.reconcileArgoCDClusterSecret(context.Background(), cr, kubeconfigWithCA(t, "first snapshot CA")); err != nil {
		t.Fatal(err)
	}
	fetcher.ca, fetcher.err = nil, errors.New("fetch timed out")
	if err := r.reconcileArgoCDClusterSecret(context.Background(), cr, kubeconfigWithCA(t, "rotated snapshot CA")); err != nil {
		t.Fatal(err)
	}
	if got := argoCDSecretCA(t, c, cr); got != "rotated snapshot CA" {
		t.Fatalf("with a new kubeconfig and a failed fetch the Secret holds %q, want the new kubeconfig's CA", got)
	}
}
