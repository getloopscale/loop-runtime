// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// makeLoopRuntimeAPIDeployment is the API Deployment the seeds that restart it expect.
func makeLoopRuntimeAPIDeployment() *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "loop-runtime-system", Name: "loop-runtime-api"},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
	}
}
