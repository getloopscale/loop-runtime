// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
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
	// The deploy of fa42117 ran the journeys with the per-tenant token in warn mode and the
	// webhook reported no failed signature read, where the run before it reported 22.
	if got := dig(policy, "spec", "mode"); got != "enforce" {
		t.Errorf("tenant policy mode = %v, want enforce: an unsigned tenant image must not run", got)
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

// minterTag stands for the develop build of the minter image a staging environment pins in
// platformImages.tags once CI has published it.
const minterTag = "develop-abc1234"

// stagingCellWithMinter renders the staging cell's admission-policies release with the minter
// image pinned, as staging.yaml pins it after the image is published.
func stagingCellWithMinter(t *testing.T) string {
	t.Helper()
	return stagingCellWithMinterTag(t, minterTag)
}

// stagingCellWithMinterTag renders the same release with the minter tag set to tag; an
// empty tag stands for an environment that pins no minter image.
func stagingCellWithMinterTag(t *testing.T, tag string) string {
	t.Helper()
	if _, err := chartrender.NewOptions(filepath.Join(repoRoot(t), "charts/loop-runtime-admission-policies"), ""); err != nil {
		t.Fatalf("resolve the dependencies of the admission-policies chart: %v", err)
	}
	return helmfileRun(t, stagingMonitoringOutputs(),
		"-f", "infra/helmfile/cell.helmfile.yaml.gotmpl", "-e", "staging",
		"--state-values-set", "platformImages.tags.loopruntime-registry-token-minter="+tag,
		"--selector", "name=admission-policies", "template")
}

// #56: the policy-controller reads a tenant image's signature with the signaturePullSecrets
// of the tenant policy, looked up in the namespace of the pod being admitted. The one token
// External Secrets kept in cosign-system was never found there, so the read was anonymous
// and the registry answered UNAUTHORIZED. The minter keeps a tenant-registry-token Secret in
// every opted-in tenant namespace, minted as the cell's registry-token role narrowed by a
// session policy to that tenant's repositories.
func TestStagingCell_MintsAPerTenantRegistryToken(t *testing.T) {
	rendered := stagingCellWithMinter(t)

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

	for _, kind := range []string{"ExternalSecret", "ECRAuthorizationToken"} {
		if found := renderedObjectsOfKind(t, rendered, kind); len(found) != 0 {
			t.Errorf("the cell still renders %d %s for the registry token; the minter replaced it", len(found), kind)
		}
	}

	sa := renderedObject(t, rendered, "ServiceAccount", "tenant-registry-token")
	if sa == nil {
		t.Fatal("the staging cell renders no tenant-registry-token ServiceAccount")
	}
	if got, _ := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn").(string); !strings.HasSuffix(got, ":role/loop-runtime-staging-cell-0-registry-token") {
		t.Errorf("tenant-registry-token role = %q, want the cell's registry-token role", got)
	}

	deploy := renderedObject(t, rendered, "Deployment", "tenant-registry-token-minter")
	if deploy == nil {
		t.Fatal("the staging cell renders no tenant-registry-token-minter Deployment")
	}
	if got := dig(deploy, "metadata", "namespace"); got != "cosign-system" {
		t.Errorf("minter namespace = %v, want cosign-system (the role trusts cosign-system:tenant-registry-token alone)", got)
	}
	pod := dig(deploy, "spec", "template", "spec")
	if got := dig(pod, "serviceAccountName"); got != "tenant-registry-token" {
		t.Errorf("minter serviceAccountName = %v, want tenant-registry-token", got)
	}
	containers := asSlice(dig(pod, "containers"))
	if len(containers) != 1 {
		t.Fatalf("minter has %d containers, want one", len(containers))
	}
	if got := dig(containers[0], "image"); got != "ghcr.io/getloopscale/loopruntime-registry-token-minter:"+minterTag {
		t.Errorf("minter image = %v, want the published loopruntime-registry-token-minter pinned in platformImages", got)
	}
	var args []string
	for _, a := range asSlice(dig(containers[0], "args")) {
		args = append(args, a.(string))
	}
	for _, want := range []string{
		"--repository-prefix=loop-runtime-tenants",
		"--registry-host=172.29.0.1:9597",
		"--secret-name=tenant-registry-token",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("minter args %v lack %s", args, want)
		}
	}
	env := map[string]any{}
	for _, e := range asSlice(dig(containers[0], "env")) {
		env[dig(e, "name").(string)] = dig(e, "value")
	}
	if env["AWS_REGION"] != "us-east-1" {
		t.Errorf("minter AWS_REGION = %v, want us-east-1", env["AWS_REGION"])
	}
	if got := dig(containers[0], "securityContext", "readOnlyRootFilesystem"); got != true {
		t.Errorf("minter readOnlyRootFilesystem = %v, want true", got)
	}
}

// The minter reads namespaces and writes one Secret name in each. Kubernetes cannot bind
// create to a resourceName (the name is not in the request URL), so create is cluster-wide,
// and a ValidatingAdmissionPolicy holds the minter to that one name in opted-in tenant
// namespaces. It may never list or watch Secrets.
func TestStagingCell_RegistryTokenMinterRBACIsNarrow(t *testing.T) {
	rendered := stagingCellWithMinter(t)

	role := renderedObject(t, rendered, "ClusterRole", "tenant-registry-token-minter")
	if role == nil {
		t.Fatal("no tenant-registry-token-minter ClusterRole")
	}
	type rule struct{ resources, verbs, names string }
	var got []rule
	for _, r := range asSlice(dig(role, "rules")) {
		join := func(key string) string {
			var parts []string
			for _, v := range asSlice(dig(r, key)) {
				parts = append(parts, v.(string))
			}
			slices.Sort(parts)
			return strings.Join(parts, ",")
		}
		got = append(got, rule{join("resources"), join("verbs"), join("resourceNames")})
	}
	want := []rule{
		{"namespaces", "get,list,watch", ""},
		{"secrets", "create", ""},
		{"secrets", "delete,get,update", "tenant-registry-token"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("ClusterRole rules = %+v, want %+v", got, want)
	}

	binding := renderedObject(t, rendered, "ClusterRoleBinding", "tenant-registry-token-minter")
	if binding == nil {
		t.Fatal("no tenant-registry-token-minter ClusterRoleBinding")
	}
	subjects := asSlice(dig(binding, "subjects"))
	if len(subjects) != 1 || dig(subjects[0], "name") != "tenant-registry-token" || dig(subjects[0], "namespace") != "cosign-system" {
		t.Errorf("binding subjects = %v, want only cosign-system/tenant-registry-token", subjects)
	}

	vap := renderedObject(t, rendered, "ValidatingAdmissionPolicy", "tenant-registry-token-minter-writes")
	if vap == nil {
		t.Fatal("no ValidatingAdmissionPolicy holding the minter's Secret creates to one name")
	}
	conditions, _ := dig(vap, "spec", "matchConditions", 0, "expression").(string)
	if !strings.Contains(conditions, "system:serviceaccount:cosign-system:tenant-registry-token") {
		t.Errorf("the policy does not match the minter's identity: %q", conditions)
	}
	var rules []string
	for _, v := range asSlice(dig(vap, "spec", "validations")) {
		rules = append(rules, dig(v, "expression").(string))
	}
	all := strings.Join(rules, "\n")
	for _, want := range []string{`object.metadata.name == "tenant-registry-token"`, "policy.sigstore.dev/include", "runtime.getloopscale.com/tenant"} {
		if !strings.Contains(all, want) {
			t.Errorf("the minter's write policy does not check %s: %v", want, rules)
		}
	}
	vapBinding := renderedObject(t, rendered, "ValidatingAdmissionPolicyBinding", "tenant-registry-token-minter-writes")
	if vapBinding == nil {
		t.Fatal("no binding for the minter's write policy")
	}
	actions := asSlice(dig(vapBinding, "spec", "validationActions"))
	if len(actions) == 0 || actions[0] != "Deny" {
		t.Errorf("the minter's write policy binding actions = %v, want Deny", actions)
	}
}

// Until the minter image is published and pinned, the cell renders no minter and no
// signature pull secret, and nothing from the External Secrets token either. The policy
// reads signatures anonymously, as every tenant namespace did before.
func TestStagingCell_NoRegistryTokenUntilTheMinterImageIsPinned(t *testing.T) {
	rendered := stagingCellWithMinterTag(t, "")
	// The cell delivery roles (rbac-cell-delivery.yaml) render on every cell; any other
	// ClusterRole here would be the minter's.
	cellDeliveryRoles := map[string]bool{
		"loop-runtime-delivery-agent": true, "loop-runtime-delivery-operator": true, "loop-runtime-cell-registry-writer": true,
		"loop-runtime-delivery-operator-inventory": true, "loop-runtime-delivery-agent-namespaces": true,
	}
	for _, kind := range []string{"Deployment", "ExternalSecret", "ECRAuthorizationToken", "ClusterRole"} {
		var found []string
		for _, obj := range renderedObjectsOfKind(t, rendered, kind) {
			name, _ := dig(obj, "metadata", "name").(string)
			if kind == "ClusterRole" && cellDeliveryRoles[name] {
				continue
			}
			found = append(found, name)
		}
		if len(found) != 0 {
			t.Errorf("without a pinned minter image the cell renders %s %v", kind, found)
		}
	}
	policy := renderedObject(t, rendered, "ClusterImagePolicy", "loop-runtime-tenant-images")
	if policy == nil {
		t.Fatal("the staging cell renders no loop-runtime-tenant-images ClusterImagePolicy")
	}
	if src := dig(policy, "spec", "authorities", 0, "source"); src != nil {
		t.Errorf("tenant policy source = %v, want none without a minter", src)
	}
}

// staging.yaml pins the minter image CI published, so the staging cell runs the minter and
// the tenant policy reads signatures with the per-tenant token.
func TestStagingCell_PinsTheRegistryTokenMinter(t *testing.T) {
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingMonitoringOutputs()...)
	if renderedObject(t, rendered, "Deployment", "tenant-registry-token-minter") == nil {
		t.Fatal("staging renders no tenant-registry-token-minter Deployment; pin platformImages.tags.loopruntime-registry-token-minter")
	}
	policy := renderedObject(t, rendered, "ClusterImagePolicy", "loop-runtime-tenant-images")
	if policy == nil {
		t.Fatal("the staging cell renders no loop-runtime-tenant-images ClusterImagePolicy")
	}
	if src := dig(policy, "spec", "authorities", 0, "source"); src == nil {
		t.Error("the tenant policy names no signature pull secret although staging pins the minter")
	}
}

// Nothing on the cell uses External Secrets' ECR generator any more, so the cell's External
// Secrets no longer points ECR at the emulator.
func TestStagingCell_ExternalSecretsNoLongerCallsECR(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "staging", "external-secrets", stagingMonitoringOutputs()...)
	env := map[string]any{}
	for _, e := range asSlice(dig(values, "extraEnv")) {
		env[dig(e, "name").(string)] = dig(e, "value")
	}
	for _, name := range []string{"AWS_SECRETSMANAGER_ENDPOINT", "AWS_STS_ENDPOINT"} {
		if env[name] != "https://172.29.0.1:9597" {
			t.Errorf("external-secrets %s = %v, want the emulator", name, env[name])
		}
	}
	if _, ok := env["AWS_ECR_ENDPOINT"]; ok {
		t.Error("external-secrets still sets AWS_ECR_ENDPOINT, which only the removed ECR generator read")
	}
}

// The chart refuses a minter it cannot run: no image tag, no role, no repository prefix.
func TestAdmissionPoliciesChart_RegistryTokenNeedsImageRoleAndPrefix(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	base := map[string]string{
		"tenantImagePolicy.enabled":                        "true",
		"tenantImagePolicy.imageGlobs[0]":                  "r.example/loop-runtime-tenants/**",
		"tenantImagePolicy.publicKeySecret":                "tenant-signing-pubkey",
		"tenantImagePolicy.registryToken.enabled":          "true",
		"tenantImagePolicy.registryToken.region":           "us-east-1",
		"tenantImagePolicy.registryToken.roleArn":          "arn:aws:iam::123456789012:role/x-cell-0-registry-token",
		"tenantImagePolicy.registryToken.repositoryPrefix": "loop-runtime-tenants",
		"tenantImagePolicy.registryToken.image.tag":        "v1.2.3",
	}
	if _, err := renderChartE(t, chart, "admission-policies", base); err != nil {
		t.Fatalf("a complete registry token configuration does not render: %v", err)
	}
	for _, missing := range []string{"image.tag", "roleArn", "repositoryPrefix", "region"} {
		set := map[string]string{}
		for k, v := range base {
			set[k] = v
		}
		set["tenantImagePolicy.registryToken."+missing] = ""
		if _, err := renderChartE(t, chart, "admission-policies", set); err == nil {
			t.Errorf("the chart renders a minter without registryToken.%s", missing)
		}
	}
}
