// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

const pinnedVersion = "0b7e4f7a-2d1c-4c3e-9a51-7f0e6d1c2b3a"

// pinnedExternalSecret is the ExternalSecret a snapshot holds for one pinned secret version
// of a workload (api/internal/manifests/snapshot_secrets.go), labelled as the cell labels
// every object of the environment.
func pinnedExternalSecret(ns, workload string, id loopruntimev1.EnvironmentIdentity, mutate func(spec map[string]any)) *unstructured.Unstructured {
	name := workload + "-secrets-" + pinnedVersion
	spec := map[string]any{
		"refreshPolicy":  "CreatedOnce",
		"secretStoreRef": map[string]any{"name": "loop-runtime-broker", "kind": "ClusterSecretStore"},
		"target":         map[string]any{"name": name, "creationPolicy": "Owner"},
		"data": []any{map[string]any{
			"secretKey": "DATABASE_URL",
			"remoteRef": map[string]any{"key": id.TenantID, "property": "DATABASE_URL." + pinnedVersion, "decodingStrategy": "Base64"},
		}},
	}
	if mutate != nil {
		mutate(spec)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ExternalSecret",
		"metadata": map[string]any{
			"name": name, "namespace": ns,
			"labels": map[string]any{
				"runtime.getloopscale.com/tenant-id":       id.TenantID,
				"runtime.getloopscale.com/project-id":      id.ProjectID,
				"runtime.getloopscale.com/environment-uid": id.EnvironmentUID,
			},
		},
		"spec": spec,
	}}
}

// The cell operator writes the ExternalSecret of a pinned secret version only as the
// snapshot renders it: it reads the version once from the broker, every value from its own
// tenant's path, into a Secret it owns, and nothing else of the store. A forged snapshot
// cannot make the cell read another tenant's secrets, since the broker serves every tenant
// placed on the cell.
func TestExternalSecretReadsOnlyItsTenantsPath(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	const message = "reads its own tenant's secret versions from loop-runtime-broker, once"

	expectAllowed(t, "operator creates the ExternalSecret of a pinned version",
		c.operator.Create(ctx, pinnedExternalSecret(ns.Name, "shop-api", tenantA, nil)))

	refused := map[string]func(spec map[string]any){
		"reads another tenant's path": func(s map[string]any) {
			s["data"].([]any)[0].(map[string]any)["remoteRef"].(map[string]any)["key"] = tenantB.TenantID
		},
		"reads a whole path with dataFrom": func(s map[string]any) {
			s["dataFrom"] = []any{map[string]any{"extract": map[string]any{"key": tenantA.TenantID}}}
		},
		"reads from another store": func(s map[string]any) {
			s["secretStoreRef"] = map[string]any{"name": "platform-store", "kind": "ClusterSecretStore"}
		},
		"reads from a namespaced store": func(s map[string]any) {
			s["secretStoreRef"] = map[string]any{"name": "loop-runtime-broker", "kind": "SecretStore"}
		},
		"refreshes the version": func(s map[string]any) {
			s["refreshPolicy"] = "Periodic"
			s["refreshInterval"] = "30s"
		},
		"writes a Secret of another name": func(s map[string]any) {
			s["target"] = map[string]any{"name": "app-env", "creationPolicy": "Owner"}
		},
		"merges into a Secret it does not own": func(s map[string]any) {
			s["target"].(map[string]any)["creationPolicy"] = "Merge"
		},
		"reads one value from another store": func(s map[string]any) {
			s["data"].([]any)[0].(map[string]any)["sourceRef"] = map[string]any{"storeRef": map[string]any{"name": "platform-store", "kind": "ClusterSecretStore"}}
		},
		"templates the Secret": func(s map[string]any) {
			s["target"].(map[string]any)["template"] = map[string]any{"data": map[string]any{"X": "{{ .DATABASE_URL }}"}}
		},
		"names a value after another secret": func(s map[string]any) {
			s["data"].([]any)[0].(map[string]any)["secretKey"] = "OTHER_KEY"
		},
		"reads a current value instead of a version": func(s map[string]any) {
			s["data"].([]any)[0].(map[string]any)["remoteRef"].(map[string]any)["property"] = "DATABASE_URL.proj-shop-a.production"
		},
	}
	for what, mutate := range refused {
		es := pinnedExternalSecret(ns.Name, "shop-web", tenantA, mutate)
		expectPolicy(t, "operator creates an ExternalSecret that "+what, c.operator.Create(ctx, es), writesPolicy, message)
	}
	expectPolicy(t, "operator creates an ExternalSecret labelled for another tenant",
		c.operator.Create(ctx, pinnedExternalSecret(ns.Name, "shop-jobs", tenantB, func(s map[string]any) {
			s["data"].([]any)[0].(map[string]any)["remoteRef"].(map[string]any)["key"] = tenantA.TenantID
		})), writesPolicy, "is not labelled with the tenant")
	expectRBAC(t, "tenant controller creates an ExternalSecret",
		c.registry.Create(ctx, pinnedExternalSecret(ns.Name, "shop-other", tenantA, nil)))
}

// A workload mounts the Secret of a pinned version of its own, named after it, beside the
// Secrets the registration authorizes; never the pinned Secret of another workload, which
// holds another app's values.
func TestWorkloadMountsOnlyItsOwnPinnedSecrets(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	mount := func(name string) func(*appsv1.Deployment) {
		return func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].EnvFrom[0].SecretRef.Name = name }
	}
	expectAllowed(t, "operator creates a workload that mounts its pinned Secret",
		c.operator.Create(ctx, deployment(ns.Name, "shop-api", tenantA, digestImage, mount("shop-api-secrets-"+pinnedVersion))))
	const message = "loads only the Secrets the environment's registration authorizes"
	for what, name := range map[string]string{
		"another workload's pinned Secret":       "shop-api-secrets-" + pinnedVersion,
		"a pinned Secret that is not a version":  "shop-web-secrets-latest",
		"a Secret that only starts like its own": "shop-web-secrets-" + pinnedVersion + "-x",
	} {
		expectPolicy(t, "operator creates a workload that mounts "+what,
			c.operator.Create(ctx, deployment(ns.Name, "shop-web", tenantA, digestImage, mount(name))), writesPolicy, message)
	}
	// The snapshot pins secrets for its Deployments only: a Job, whose pod a run starts, is
	// held to the Secrets the registration authorizes, even under the name of its own.
	run := c.namespace(t, "shop-production-a-run", tenantA, 1, loopruntimev1.NamespaceRoleRun)
	p := podSpec(digestImage)
	p.RestartPolicy = corev1.RestartPolicyNever
	p.Containers[0].EnvFrom[0].SecretRef.Name = "shop-run-secrets-" + pinnedVersion
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-run", Namespace: run.Name, Labels: map[string]string{
			"runtime.getloopscale.com/tenant-id": tenantA.TenantID, "runtime.getloopscale.com/project-id": tenantA.ProjectID,
			"runtime.getloopscale.com/environment-uid": tenantA.EnvironmentUID,
		}},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: p}},
	}
	expectPolicy(t, "operator creates a Job that mounts a pinned Secret of its name", c.operator.Create(ctx, job), writesPolicy, message)
}
