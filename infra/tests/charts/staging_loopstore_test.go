// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"testing"
)

// loopstore holds the files of a workspace: their metadata in a database of its own on
// platform-postgres, their bytes in an S3 bucket it reaches with the IAM role of its service
// account. loop-console proxies to it and names the tenant in a header, which loopstore trusts,
// so loop-console is the only caller admitted.
func renderStagingLoopstore(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopstore",
		"infra/helm/data-plane-service", stagingOutputs...)
}

func TestStaging_RunsLoopstoreOnThePlatformPostgres(t *testing.T) {
	if !releaseInEnvironment(t, "staging", "loopstore").Installed {
		t.Fatal("staging does not install the loopstore release")
	}
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	db := renderedObject(t, database, "Database", "platform-postgres-loopstore")
	if db == nil {
		t.Fatal("platform-postgres renders no Database for loopstore")
	}
	if got := dig(db, "spec", "owner"); got != "loopstore" {
		t.Errorf("the loopstore database is owned by %v, want loopstore", got)
	}
	release := renderStagingLoopstore(t)
	if len(renderedObjectsOfKind(t, release, "StatefulSet")) != 0 {
		t.Error("the loopstore release runs a PostgreSQL of its own")
	}
	if renderedObject(t, release, "ExternalSecret", "loopstore-postgres-role") == nil {
		t.Error("the loopstore release does not write the Secret its database role reads")
	}
}

func TestStaging_LoopstoreRunsThePublishedImageInHeaderMode(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopstore(t), "Deployment", "loopstore")
	if deployment == nil {
		t.Fatal("the loopstore release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)

	image, _ := dig(container, "image").(string)
	if !regexp.MustCompile(`^ghcr\.io/getloopscale/loopstore:develop-[0-9a-f]{7}$`).MatchString(image) {
		t.Errorf("loopstore runs %q, want ghcr.io/getloopscale/loopstore at a develop build", image)
	}
	if got := dig(deployment, "spec", "template", "spec", "securityContext", "runAsUser"); got != 65532 {
		t.Errorf("loopstore runs as uid %v, want the distroless nonroot user 65532", got)
	}
	env := map[string]any{}
	names := containerEnvNames(t, deployment)
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)] = m["value"]
	}
	if env["STORAGE_AUTH_MODE"] != "header" {
		t.Errorf("STORAGE_AUTH_MODE = %v, want header", env["STORAGE_AUTH_MODE"])
	}
	bucket, _ := env["STORAGE_S3_BUCKET"].(string)
	if !regexp.MustCompile(`-workspace-files-[0-9]{12}$`).MatchString(bucket) {
		t.Errorf("STORAGE_S3_BUCKET = %q, want <namePrefix>-workspace-files-<account>", bucket)
	}
	for _, name := range []string{"STORAGE_DATABASE_URL", "STORAGE_SHARE_SECRET"} {
		if !names[name] {
			t.Errorf("loopstore is not given %s", name)
		}
	}
	// The bucket is reached with the role, never with a long-lived key.
	for _, name := range []string{"STORAGE_S3_ACCESS_KEY", "STORAGE_S3_SECRET_KEY", "STORAGE_DEV_KEY"} {
		if names[name] {
			t.Errorf("loopstore is given %s on staging", name)
		}
	}
}

func TestStaging_LoopstoreRunsOnTheRoleOfItsServiceAccount(t *testing.T) {
	release := renderStagingLoopstore(t)

	sa := renderedObject(t, release, "ServiceAccount", "loopstore")
	if sa == nil {
		t.Fatal("the loopstore release renders no ServiceAccount")
	}
	role, _ := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn").(string)
	if !regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/.+-core-loopstore$`).MatchString(role) {
		t.Errorf("role annotation = %q, want the <namePrefix>-core-loopstore role", role)
	}
	if got := dig(renderedObject(t, release, "Deployment", "loopstore"), "spec", "template", "spec", "serviceAccountName"); got != "loopstore" {
		t.Errorf("serviceAccountName = %v, want loopstore", got)
	}
}

func TestStaging_OnlyLoopConsoleReachesLoopstore(t *testing.T) {
	np := renderedObject(t, renderStagingLoopstore(t), "NetworkPolicy", "loopstore")
	if np == nil {
		t.Fatal("the loopstore release renders no NetworkPolicy")
	}
	peer := dig(np, "spec", "ingress").([]any)[0].(map[string]any)["from"].([]any)
	if len(peer) != 1 {
		t.Fatalf("loopstore admits %d peers, want loop-console alone", len(peer))
	}
	p := peer[0].(map[string]any)
	if dig(p, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "loop-runtime-system" ||
		dig(p, "podSelector", "matchLabels", "app.kubernetes.io/name") != "loop-console" {
		t.Errorf("loopstore admits %v, want loop-console in loop-runtime-system", p)
	}
}

func TestStaging_LoopConsoleProxiesStorageToLoopstore(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console",
		"charts/loop-console", stagingOutputs...)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")

	if got := dig(config, "data", "STORAGE_UPSTREAM_URL"); got != "http://loopstore.loop-runtime-data-plane.svc.cluster.local:8080" {
		t.Errorf("STORAGE_UPSTREAM_URL = %v, want loopstore's in-cluster address", got)
	}
}

// The status page probes STORAGE_BASE_URL, a variable of its own: with only the proxy address
// set, staging served the files screens and still listed loopstore as NOT CONFIGURED.
func TestStaging_LoopConsoleStatusProbesLoopstore(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console",
		"charts/loop-console", stagingOutputs...)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")

	if got := dig(config, "data", "STORAGE_BASE_URL"); got != "http://loopstore.loop-runtime-data-plane.svc.cluster.local:8080" {
		t.Errorf("STORAGE_BASE_URL = %v, want loopstore's in-cluster address", got)
	}
}

// Browsers send Workspace uploads straight to object storage through a presigned URL, and
// they cannot reach the in-cluster emulator. loopstore signs those URLs for the public host
// the edge serves, which only passes presigned S3 requests for the workspace bucket.
func TestStaging_LoopstoreSignsURLsForThePublicObjectStorageHost(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopstore(t), "Deployment", "loopstore")
	if deployment == nil {
		t.Fatal("the loopstore release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)

	var got any
	for _, e := range dig(container, "env").([]any) {
		if m := e.(map[string]any); m["name"] == "STORAGE_S3_PUBLIC_ENDPOINT" {
			got = m["value"]
		}
	}

	if got != "https://s3.staging.getloopscale.app" {
		t.Errorf("STORAGE_S3_PUBLIC_ENDPOINT = %v, want https://s3.staging.getloopscale.app", got)
	}
}
