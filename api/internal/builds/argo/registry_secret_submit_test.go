// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

var secretGVRForTest = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// fakeBuildCluster names a created workflow as the API server does for generateName and
// gives it a UID, and can refuse the Secret.
func fakeBuildCluster(t *testing.T, secretErr error) (*WorkflowSubmitter, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{WorkflowGVR: "WorkflowList", secretGVRForTest: "SecretList"})
	client.PrependReactor("create", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		obj.SetName(obj.GetGenerateName() + "x7k2p")
		obj.SetUID("0b1c2d3e-uid")
		return false, nil, nil
	})
	if secretErr != nil {
		client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, secretErr
		})
	}
	params := testInfraParams()
	params.Env = "staging"
	return &WorkflowSubmitter{client: client, builder: NewWorkflowBuilder(params)}, client
}

// The build's registry credential is written as its own Secret, owned by its Workflow, so
// the Secret goes when the Workflow goes.
func TestSubmitWritesTheBuildsRegistrySecretOwnedByItsWorkflow(t *testing.T) {
	s, client := fakeBuildCluster(t, nil)
	spec := testSpec()
	spec.Namespace = "argo"
	spec.RegistryConfig = []byte(`{"auths":{"registry.test":{"auth":"QVdTOnBhc3M="}}}`)

	name, err := s.Submit(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := client.Resource(secretGVRForTest).Namespace("argo").Get(context.Background(), naming.RegistrySecretName("build-001"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the build's registry Secret was not written: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(secret.Object, "stringData")
	if data["config.json"] != string(spec.RegistryConfig) {
		t.Errorf("config.json = %q", data["config.json"])
	}
	owners := secret.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "Workflow" || owners[0].APIVersion != "argoproj.io/v1alpha1" ||
		owners[0].Name != name || owners[0].UID != "0b1c2d3e-uid" {
		t.Errorf("owners = %+v, want the Workflow %s", owners, name)
	}
}

// A build with no registry credential is refused before anything is created.
func TestSubmitRefusesABuildWithNoRegistryCredential(t *testing.T) {
	s, client := fakeBuildCluster(t, nil)
	spec := testSpec()
	spec.Namespace = "argo"
	if _, err := s.Submit(context.Background(), spec); err == nil {
		t.Fatal("a build with no registry credential was submitted")
	}
	if list, _ := client.Resource(WorkflowGVR).Namespace("argo").List(context.Background(), metav1.ListOptions{}); len(list.Items) != 0 {
		t.Errorf("%d workflows created", len(list.Items))
	}
}

// When the Secret cannot be written the Workflow is deleted and the submission fails: a
// workflow whose pods wait for a Secret that never comes holds the build until its deadline.
func TestSubmitDeletesTheWorkflowWhenItsSecretCannotBeWritten(t *testing.T) {
	s, client := fakeBuildCluster(t, errors.New("secrets is forbidden"))
	spec := testSpec()
	spec.Namespace = "argo"
	spec.RegistryConfig = []byte(`{"auths":{}}`)
	if _, err := s.Submit(context.Background(), spec); err == nil {
		t.Fatal("the submission succeeded without the build's Secret")
	}
	if list, _ := client.Resource(WorkflowGVR).Namespace("argo").List(context.Background(), metav1.ListOptions{}); len(list.Items) != 0 {
		t.Errorf("%d workflows left behind", len(list.Items))
	}
}
