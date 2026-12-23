//go:build envtest

// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

// The submitter against an API server that serves the Workflow CRD the build cluster runs
// (testdata/crds, the full schema chart argo-workflows installs). No Argo controller runs, so
// these tests prove what the API server holds after each call, not what Argo does with it.
//
// Run: KUBEBUILDER_ASSETS=<envtest binaries> go test -tags envtest ./internal/builds/argo/
// (ci.yml, the api shard of the go job).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
)

const envtestContext = "envtest"

// startBuildAPIServer starts an API server with the Workflow CRD and returns its config and
// a kubeconfig file for it, whose current context is envtestContext.
func startBuildAPIServer(t *testing.T) (*rest.Config, string) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("testdata", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest (KUBEBUILDER_ASSETS=%q): %v", os.Getenv("KUBEBUILDER_ASSETS"), err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters[envtestContext] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kubeconfig.AuthInfos[envtestContext] = &clientcmdapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}
	kubeconfig.Contexts[envtestContext] = &clientcmdapi.Context{Cluster: envtestContext, AuthInfo: envtestContext}
	kubeconfig.CurrentContext = envtestContext
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*kubeconfig, path); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return cfg, path
}

type envtestBuildCluster struct {
	cfg       WorkflowSubmitterConfig
	submitter *WorkflowSubmitter
	dynamic   dynamic.Interface
}

func newEnvtestBuildCluster(t *testing.T, namespaces ...string) *envtestBuildCluster {
	t.Helper()
	restCfg, kubeconfig := startBuildAPIServer(t)
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("clientset: %v", err)
	}
	ctx := context.Background()
	for _, ns := range namespaces {
		if _, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create namespace %s: %v", ns, err)
		}
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("dynamic client: %v", err)
	}
	cfg := WorkflowSubmitterConfig{
		Kubeconfig:       kubeconfig,
		Context:          envtestContext,
		RegistryURL:      "registry.build.test:5000",
		RegistryInsecure: true,
		BaseDomain:       "apps.build.test",
	}
	submitter, err := NewWorkflowSubmitter(cfg)
	if err != nil {
		t.Fatalf("NewWorkflowSubmitter: %v", err)
	}
	return &envtestBuildCluster{cfg: cfg, submitter: submitter, dynamic: dyn}
}

func envtestWorkflowSpec(buildID string, apps ...deploycontracts.AppSpec) deploycontracts.WorkflowSpec {
	return deploycontracts.WorkflowSpec{
		// The submitter writes the build's own registry Secret; the test registry
		// takes pushes with no credential.
		RegistryConfig: []byte(`{"auths":{}}`),
		BuildID:        buildID,
		TenantID:       "acme",
		SourceDigest:   testSourceDigest,
		SourceSize:     testSourceSize,
		SourceObjectID: testSourceObject,
		ProjectID:      "my-app",
		Environment:    "production",
		CommitSHA:      "abc123def456",
		Namespace:      "build-acme",
		Apps:           apps,
		Plan:           planFromApps(apps),
	}
}

// normalizedJSON round-trips v through JSON, so a typed value and what the API server
// returns compare as the same maps.
func normalizedJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// The API server keeps the whole Workflow the builder makes: the full schema prunes a field
// it does not know without an error, so a field the builder sets and Argo's schema lacks
// would reach the build cluster as nothing.
func TestWorkflowSubmitter_TheBuildClusterKeepsEveryFieldOfTheWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		apps []deploycontracts.AppSpec
	}{
		{"one server", []deploycontracts.AppSpec{{Name: "api", Type: "server", Port: 3000}}},
		{"server and worker", []deploycontracts.AppSpec{{Name: "api", Type: "server", Port: 3000}, {Name: "worker", Type: "worker"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newEnvtestBuildCluster(t, "build-acme")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			spec := envtestWorkflowSpec("bld-keep", tc.apps...)

			name, err := c.submitter.Submit(ctx, spec)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			stored, err := c.dynamic.Resource(workflowGVR).Namespace("build-acme").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get the submitted workflow %s: %v", name, err)
			}

			want, err := NewWorkflowBuilder(c.cfg.infraParams()).Build(spec)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			wantObj, err := want.ToDict()
			if err != nil {
				t.Fatalf("ToDict: %v", err)
			}
			if got, want := normalizedJSON(t, stored.Object["spec"]), normalizedJSON(t, wantObj["spec"]); !reflect.DeepEqual(got, want) {
				gotJSON, _ := json.MarshalIndent(got, "", " ")
				wantJSON, _ := json.MarshalIndent(want, "", " ")
				t.Fatalf("the stored spec differs from the built one (a field the schema prunes?)\nstored: %s\nbuilt:  %s", gotJSON, wantJSON)
			}
			wantMeta, _ := wantObj["metadata"].(map[string]any)
			for _, field := range []string{"labels", "annotations"} {
				if got, want := normalizedJSON(t, stored.Object["metadata"].(map[string]any)[field]), normalizedJSON(t, wantMeta[field]); !reflect.DeepEqual(got, want) {
					t.Errorf("metadata.%s = %v, want %v", field, got, want)
				}
			}
			if gen, _ := wantMeta["generateName"].(string); stored.GetGenerateName() != gen || len(name) <= len(gen) {
				t.Errorf("name %q from generateName %q, want a name generated from %q", name, stored.GetGenerateName(), gen)
			}
		})
	}
}

// Cancel asks Argo to stop the workflow through spec.shutdown; Delete removes it, and a
// second Delete of the same workflow is not an error. GetStatus reads a removed workflow as
// gone, nil and nil.
func TestWorkflowSubmitter_CancelStopsAndDeleteRemovesTheWorkflow(t *testing.T) {
	c := newEnvtestBuildCluster(t, "build-acme")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	name, err := c.submitter.Submit(ctx, envtestWorkflowSpec("bld-cancel", deploycontracts.AppSpec{Name: "api", Type: "server", Port: 3000}))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if err := c.submitter.Cancel(ctx, "build-acme", name); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	stored, err := c.dynamic.Resource(workflowGVR).Namespace("build-acme").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after Cancel: %v", err)
	}
	if shutdown := stored.Object["spec"].(map[string]any)["shutdown"]; shutdown != "Stop" {
		t.Errorf("spec.shutdown = %v after Cancel, want Stop", shutdown)
	}

	if err := c.submitter.Delete(ctx, "build-acme", name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := c.dynamic.Resource(workflowGVR).Namespace("build-acme").Get(ctx, name, metav1.GetOptions{}); err == nil {
		t.Error("the workflow is still there after Delete")
	}
	if err := c.submitter.Delete(ctx, "build-acme", name); err != nil {
		t.Errorf("a second Delete: %v, want nil (already gone)", err)
	}
	if status, err := c.submitter.GetStatus(ctx, "build-acme", name); err != nil || status != nil {
		t.Errorf("GetStatus of a deleted workflow = %+v, %v, want nil, nil", status, err)
	}
}

// Cancel of a workflow that does not exist is an error, so the caller does not record a
// stop that never happened.
func TestWorkflowSubmitter_CancelOfAMissingWorkflowFails(t *testing.T) {
	c := newEnvtestBuildCluster(t, "build-acme")
	if err := c.submitter.Cancel(context.Background(), "build-acme", "loop-runtime-build-missing"); err == nil {
		t.Error("Cancel of a missing workflow succeeded")
	}
}
