// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// renderedReleases holds what the API's renderer emits for each modality, checked against the
// renderer by TestCellDeliveryFixturesMatchTheRenderer in api/internal/manifests.
var renderedReleases = filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-delivery")

// chainAnswers sends every ScaledObject and HPA of a rendered release to the chain admission
// as a CREATE, and returns the refusals by object.
func chainAnswers(t *testing.T, path string) (judged int, refused map[string]string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	refused = map[string]string{}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return judged, refused
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sigsyaml.YAMLToJSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		var obj struct {
			Kind     string            `json:"kind"`
			Metadata metav1.ObjectMeta `json:"metadata"`
		}
		if err := sigsyaml.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		resource := metav1.GroupVersionResource{Group: scalebounds.ScaledObjectGVK.Group, Version: "v1alpha1", Resource: "scaledobjects"}
		switch obj.Kind {
		case "ScaledObject":
		case "HorizontalPodAutoscaler":
			resource = metav1.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}
		default:
			continue
		}
		judged++
		answer := scalebounds.Admission{}.Decide(context.Background(), &admissionv1.AdmissionRequest{
			Operation: admissionv1.Create, Resource: resource, Namespace: obj.Metadata.Namespace, Name: obj.Metadata.Name,
			Object: runtime.RawExtension{Raw: raw},
		})
		if !answer.Allowed {
			refused[obj.Kind+" "+obj.Metadata.Name] = answer.Result.Message
		}
	}
}

// Every release the renderer emits without progressive delivery passes the chain admission:
// its autoscaled workloads are scaled by their canonical ScaledObject alone. With progressive
// delivery the Rollout's autoscaler is refused, which is why the guards are not registered in
// a cell until the canary pull requests of #1071 replace the Rollout (#1160).
func TestRenderedReleasesKeepOneChain(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(renderedReleases, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no rendered releases in %s: %v", renderedReleases, err)
	}
	for _, path := range files {
		name := strings.TrimSuffix(filepath.Base(path), ".yaml")
		judged, refused := chainAnswers(t, path)
		switch {
		case strings.HasPrefix(name, "canary-") && judged > 0:
			if len(refused) == 0 {
				t.Errorf("%s: the chain admits the autoscaler of the Rollout; the boundary of #1160 moved, register the guards", name)
			}
		case strings.HasSuffix(name, "-manual"):
			if judged != 0 {
				t.Errorf("%s: a release without autoscaling has %d autoscalers", name, judged)
			}
		default:
			if judged == 0 {
				t.Errorf("%s: an autoscaled release has no ScaledObject", name)
			}
			for object, msg := range refused {
				t.Errorf("%s: the chain refuses %s: %s", name, object, msg)
			}
		}
	}
}
