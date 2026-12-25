// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// The cell's delivery identity (#1094): cert-manager on the cell gets the agent's client
// certificate from OpenBao's pki-delivery CA, logging in on the cell's own JWT mount with a
// token of the issuer's service account. The key is made on the cell and only the CSR leaves.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func cellIdentityValues() map[string]string {
	v := cellDeliveryAgentValues()
	v["cellDelivery.agent.identity.enabled"] = "true"
	v["cellDelivery.agent.identity.trustDomain"] = "staging.getloopscale.com"
	return v
}

func TestTheCellGetsItsDeliveryCertificateFromOpenBao(t *testing.T) {
	rendered := renderChart(t, publishedChart(t, "loop-runtime-admission-policies"), "admission-policies", cellIdentityValues())

	issuer := renderedObject(t, rendered, "Issuer", "loop-runtime-cell-identity")
	if issuer == nil {
		t.Fatal("no Issuer loop-runtime-cell-identity")
	}
	if ns := dig(issuer, "metadata", "namespace"); ns != "loop-runtime-system" {
		t.Errorf("the Issuer is in %v, want loop-runtime-system, where the agent's Secret is", ns)
	}
	for want, field := range map[string][]any{
		"https://openbao.secrets-system.svc.cluster.local:8200": {"spec", "vault", "server"},
		"pki-delivery/sign/cell-0":                              {"spec", "vault", "path"},
		"openbao-ca":                                            {"spec", "vault", "caBundleSecretRef", "name"},
		"/v1/auth/jwt-cell-0":                                   {"spec", "vault", "auth", "kubernetes", "mountPath"},
		"cell-identity":                                         {"spec", "vault", "auth", "kubernetes", "role"},
		"loop-runtime-cell-identity-issuer":                     {"spec", "vault", "auth", "kubernetes", "serviceAccountRef", "name"},
	} {
		if got := dig(issuer, field...); got != want {
			t.Errorf("Issuer %v = %v, want %s", field, got, want)
		}
	}

	cert := renderedObject(t, rendered, "Certificate", "loop-runtime-cell-delivery-credentials")
	if cert == nil {
		t.Fatal("no Certificate loop-runtime-cell-delivery-credentials")
	}
	if dig(cert, "metadata", "namespace") != "loop-runtime-system" || dig(cert, "spec", "secretName") != "loop-runtime-cell-delivery-credentials" {
		t.Errorf("the Certificate does not write the agent's Secret in loop-runtime-system: %v", cert["metadata"])
	}
	if uris := asSlice(dig(cert, "spec", "uris")); fmt.Sprint(uris) != "[spiffe://staging.getloopscale.com/cell/cell-0]" {
		t.Errorf("uris = %v, want the cell's SPIFFE ID alone", uris)
	}
	for _, field := range []string{"dnsNames", "ipAddresses", "emailAddresses", "commonName"} {
		if dig(cert, "spec", field) != nil {
			t.Errorf("the Certificate asks for %s, which the gateway's profile has none of", field)
		}
	}
	usages := asSlice(dig(cert, "spec", "usages"))
	if !slices.Contains(usages, any("client auth")) || slices.Contains(usages, any("server auth")) {
		t.Errorf("usages = %v, want client auth and no server auth", usages)
	}
	if dig(cert, "spec", "privateKey", "rotationPolicy") != "Always" {
		t.Error("a renewal keeps the old key")
	}

	if renderedObject(t, rendered, "ServiceAccount", "loop-runtime-cell-identity-issuer") == nil {
		t.Error("no ServiceAccount loop-runtime-cell-identity-issuer")
	}
	role := renderedObject(t, rendered, "Role", "loop-runtime-cell-identity-issuer-token")
	rules := asSlice(dig(role, "rules"))
	if len(rules) != 1 || fmt.Sprint(dig(rules[0], "resources")) != "[serviceaccounts/token]" ||
		fmt.Sprint(dig(rules[0], "verbs")) != "[create]" || fmt.Sprint(dig(rules[0], "resourceNames")) != "[loop-runtime-cell-identity-issuer]" {
		t.Errorf("the token Role is not create on that one account's token: %v", rules)
	}
	binding := renderedObject(t, rendered, "RoleBinding", "loop-runtime-cell-identity-issuer-token")
	if dig(binding, "subjects", 0, "name") != "cert-manager" || dig(binding, "subjects", 0, "namespace") != "cert-manager" {
		t.Errorf("the token Role is not bound to cert-manager: %v", dig(binding, "subjects"))
	}
	if dig(binding, "roleRef", "kind") != "Role" || dig(binding, "roleRef", "name") != "loop-runtime-cell-identity-issuer-token" {
		t.Errorf("the binding grants %v, not the token Role", dig(binding, "roleRef"))
	}
	for kind, obj := range map[string]map[string]any{"Role": role, "RoleBinding": binding} {
		if ns := dig(obj, "metadata", "namespace"); ns != "loop-runtime-system" {
			t.Errorf("the token %s is in %v, not the issuer's account's namespace", kind, ns)
		}
	}
}

// Without the identity on, the agent's Secret comes from elsewhere and the chart asks for none.
func TestTheCellAsksForNoCertificateWithoutTheIdentity(t *testing.T) {
	rendered := renderChart(t, publishedChart(t, "loop-runtime-admission-policies"), "admission-policies", cellDeliveryAgentValues())
	for _, kind := range []string{"Issuer", "Certificate"} {
		if len(renderedObjectsOfKind(t, rendered, kind)) != 0 {
			t.Errorf("a %s is rendered with cellDelivery.agent.identity off", kind)
		}
	}
	v := cellIdentityValues()
	delete(v, "cellDelivery.agent.identity.trustDomain")
	if _, err := renderChartE(t, publishedChart(t, "loop-runtime-admission-policies"), "admission-policies", v); err == nil {
		t.Error("the identity renders with no trust domain")
	}
}

// Staging turns the agent and its certificate on in the cells cellIdentity names, and only
// there, pointed at the gateway's name on the cell.
func TestStagingRunsTheDeliveryAgentOnTheCellsWithAnIdentity(t *testing.T) {
	outputs := func(cell string) []string {
		var env []string
		for _, kv := range stagingOutputs {
			if !strings.HasPrefix(kv, "LOOP_RUNTIME_CELL_CONTEXT=") {
				env = append(env, kv)
			}
		}
		return append(env, "LOOP_RUNTIME_CELL_CONTEXT="+cell)
	}
	cell1 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", outputs("cell-1")...)
	agent := renderedObject(t, cell1, "Deployment", "loop-runtime-delivery-agent")
	if agent == nil {
		t.Fatal("cell-1 runs no delivery agent")
	}
	args := fmt.Sprint(dig(agent, "spec", "template", "spec", "containers", 0, "args"))
	for _, want := range []string{"--cell-id=cell-1", "--gateway-url=https://loop-runtime-cell-gateway.loop-runtime-system.svc:8443"} {
		if !strings.Contains(args, want) {
			t.Errorf("the agent's args %s lack %s", args, want)
		}
	}
	if image := dig(agent, "spec", "template", "spec", "containers", 0, "image"); !strings.HasPrefix(fmt.Sprint(image), "ghcr.io/getloopscale/loopruntime-cell-operator:develop-") {
		t.Errorf("the agent runs %v, want the pinned cell operator", image)
	}
	cert := renderedObject(t, cell1, "Certificate", "loop-runtime-cell-delivery-credentials")
	if fmt.Sprint(dig(cert, "spec", "uris")) != "[spiffe://staging.getloopscale.com/cell/cell-1]" {
		t.Errorf("cell-1's certificate names %v", dig(cert, "spec", "uris"))
	}

	// The Issuer and Certificate are cert-manager's kinds: on a rebuilt cell the release
	// waits for cert-manager, or its CRDs are not there yet.
	env := append(append([]string{}, helmfileBuildEnv...), outputs("cell-1")...)
	for _, r := range builtReleases(t, env, "cell.helmfile.yaml.gotmpl", "staging") {
		if r.Name == "admission-policies" && !slices.Contains(r.Needs, "cell-1/cert-manager/cert-manager") {
			t.Errorf("admission-policies needs %v, not cert-manager/cert-manager", r.Needs)
		}
	}

	cell0 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", outputs("cell-0")...)
	if renderedObject(t, cell0, "Deployment", "loop-runtime-delivery-agent") != nil || len(renderedObjectsOfKind(t, cell0, "Certificate")) != 0 {
		t.Error("cell-0, which cellIdentity does not name, runs the agent or asks for a certificate")
	}
}
