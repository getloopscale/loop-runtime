// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// #56: the cells admitted every tenant image without checking its cosign signature. The
// only ClusterImagePolicy matched a registry no image comes from and had a static "pass"
// authority. The tenant policy matches the tenant registry and verifies the signature with
// the public half of the key the build signs with, which the staging deploy copies from
// the build cluster into each cell. It starts in warn: a wrong key would refuse every
// tenant pod.
func TestStagingCell_VerifiesTenantImagesWithTheBuildsKey(t *testing.T) {
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingMonitoringOutputs()...)
	policy := renderedObject(t, rendered, "ClusterImagePolicy", "loop-runtime-tenant-images")
	if policy == nil {
		t.Fatal("the staging cell renders no loop-runtime-tenant-images ClusterImagePolicy")
	}
	var globs []string
	for _, image := range asSlice(dig(policy, "spec", "images")) {
		globs = append(globs, dig(image, "glob").(string))
	}
	if len(globs) != 1 || globs[0] != "172.29.0.1:9597/loop-runtime-tenants/**" {
		t.Errorf("tenant policy globs = %v, want only the tenant registry prefix", globs)
	}
	if got := dig(policy, "spec", "mode"); got != "warn" {
		t.Errorf("tenant policy mode = %v, want warn until a deploy shows it admits signed images", got)
	}
	authorities := asSlice(dig(policy, "spec", "authorities"))
	if len(authorities) != 1 {
		t.Fatalf("tenant policy has %d authorities, want one key authority", len(authorities))
	}
	if dig(authorities[0], "static") != nil {
		t.Error("the tenant policy has a static authority, which admits without a signature")
	}
	if got := dig(authorities[0], "key", "secretRef", "name"); got != "tenant-signing-pubkey" {
		t.Errorf("tenant policy key secretRef = %v, want tenant-signing-pubkey", got)
	}
	if strings.Contains(rendered, "cosign.key") || strings.Contains(rendered, "cosign.password") {
		t.Error("the cell's admission release names the private key")
	}
}

// #56: the policy-controller read the signature of a tenant image from the tenant registry
// without a credential and got UNAUTHORIZED, so even warn could not tell a signed image from
// an unsigned one. Each cell mints a registry token with External Secrets' ECR generator (as
// the cell's external-secrets role, which may read the tenant repositories), keeps it as a
// docker config Secret next to the policy-controller, and the tenant policy reads signatures
// with it.
func TestStagingCell_ReadsTenantSignaturesWithARegistryToken(t *testing.T) {
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingMonitoringOutputs()...)
	policy := renderedObject(t, rendered, "ClusterImagePolicy", "loop-runtime-tenant-images")
	if policy == nil {
		t.Fatal("the staging cell renders no loop-runtime-tenant-images ClusterImagePolicy")
	}
	authorities := asSlice(dig(policy, "spec", "authorities"))
	if len(authorities) != 1 {
		t.Fatalf("tenant policy has %d authorities, want one", len(authorities))
	}
	sources := asSlice(dig(authorities[0], "source"))
	if len(sources) != 1 {
		t.Fatalf("tenant policy authority has %d sources, want one with the registry token", len(sources))
	}
	pulls := asSlice(dig(sources[0], "signaturePullSecrets"))
	if len(pulls) != 1 || dig(pulls[0], "name") != "tenant-registry-token" {
		t.Errorf("signaturePullSecrets = %v, want [tenant-registry-token]", pulls)
	}

	generator := renderedObject(t, rendered, "ECRAuthorizationToken", "tenant-registry-token")
	if generator == nil {
		t.Fatal("the staging cell renders no ECRAuthorizationToken generator for the tenant registry")
	}
	if got := dig(generator, "spec", "region"); got != "us-east-1" {
		t.Errorf("generator region = %v, want us-east-1", got)
	}
	// External Secrets 0.18 signs nothing for a generator without auth (it builds an empty AWS
	// config), and the emulator then cannot tell which service a call is for. The generator
	// runs as a service account of its own, whose role reads the tenant registry and nothing
	// else; the controller's role reads the platform secrets.
	if got := dig(generator, "spec", "auth", "jwt", "serviceAccountRef", "name"); got != "tenant-registry-token" {
		t.Errorf("generator auth.jwt.serviceAccountRef = %v, want tenant-registry-token", got)
	}
	sa := renderedObject(t, rendered, "ServiceAccount", "tenant-registry-token")
	if sa == nil {
		t.Fatal("the staging cell renders no tenant-registry-token ServiceAccount")
	}
	if got, _ := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn").(string); !strings.HasSuffix(got, ":role/loop-runtime-staging-cell-0-registry-token") {
		t.Errorf("tenant-registry-token role = %q, want the cell's registry-token role", got)
	}

	es := renderedObject(t, rendered, "ExternalSecret", "tenant-registry-token")
	if es == nil {
		t.Fatal("the staging cell renders no ExternalSecret for the registry token")
	}
	if got := dig(es, "apiVersion"); got != "external-secrets.io/v1" {
		t.Errorf("ExternalSecret apiVersion = %v, want external-secrets.io/v1", got)
	}
	from := asSlice(dig(es, "spec", "dataFrom"))
	if len(from) != 1 || dig(from[0], "sourceRef", "generatorRef", "kind") != "ECRAuthorizationToken" ||
		dig(from[0], "sourceRef", "generatorRef", "name") != "tenant-registry-token" {
		t.Errorf("dataFrom = %v, want the tenant-registry-token generator", from)
	}
	if got := dig(es, "spec", "target", "name"); got != "tenant-registry-token" {
		t.Errorf("target name = %v, want tenant-registry-token", got)
	}
	if got := dig(es, "spec", "target", "template", "type"); got != "kubernetes.io/dockerconfigjson" {
		t.Errorf("target type = %v, want kubernetes.io/dockerconfigjson", got)
	}
	// The token lasts 12 hours; renewing at 6 keeps a valid one through a missed refresh.
	if got := dig(es, "spec", "refreshInterval"); got != "6h" {
		t.Errorf("refreshInterval = %v, want 6h", got)
	}
	config, _ := dig(es, "spec", "target", "template", "data", ".dockerconfigjson").(string)
	for _, want := range []string{"proxy_endpoint", ".username", ".password"} {
		if !strings.Contains(config, want) {
			t.Errorf(".dockerconfigjson template does not use %s: %q", want, config)
		}
	}
}

// The ECR generator of the cell's External Secrets reaches the emulator in staging, like
// Secrets Manager and STS already do (#56).
func TestStagingCell_ExternalSecretsReachesTheEmulatorForECR(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "staging", "external-secrets", stagingMonitoringOutputs()...)
	env := map[string]any{}
	for _, e := range asSlice(dig(values, "extraEnv")) {
		env[dig(e, "name").(string)] = dig(e, "value")
	}
	for _, name := range []string{"AWS_SECRETSMANAGER_ENDPOINT", "AWS_STS_ENDPOINT", "AWS_ECR_ENDPOINT"} {
		if env[name] != "https://172.29.0.1:9597" {
			t.Errorf("external-secrets %s = %v, want the emulator", name, env[name])
		}
	}
}
