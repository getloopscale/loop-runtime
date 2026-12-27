// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// The cell gateway on core (#1094): loop-runtime-api serves the cells' delivery agents over
// mutual TLS on a port of its own, with a server certificate cert-manager gets from OpenBao's
// pki-delivery CA through the core's JWT auth mount, and trusts that CA alone for clients.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTheAPIChartServesNoCellGatewayByDefault(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", nil)
	for _, unwanted := range []string{"LOOP_RUNTIME_CELL_GATEWAY_", "LOOP_RUNTIME_RUN_OUTPUT", "kind: Issuer", "kind: Certificate", "cell-gateway"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("the default render holds %q", unwanted)
		}
	}
}

func envOf(t *testing.T, deployment map[string]any) map[string]string {
	t.Helper()
	env := map[string]string{}
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		if dig(c, "name") != "api" {
			continue
		}
		list, _ := dig(c, "env").([]any)
		for _, e := range list {
			if v, ok := dig(e, "value").(string); ok {
				env[fmt.Sprint(dig(e, "name"))] = v
			}
		}
	}
	return env
}

func TestStagingServesTheCellGatewayWithACertificateFromOpenBao(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", "charts/loop-runtime-api", stagingOutputs...)

	deployment := renderedObject(t, rendered, "Deployment", "loop-runtime-api")
	if deployment == nil {
		t.Fatalf("no Deployment loop-runtime-api")
	}
	env := envOf(t, deployment)
	for name, want := range map[string]string{
		"LOOP_RUNTIME_CELL_GATEWAY_ADDR":           ":8443",
		"LOOP_RUNTIME_CELL_GATEWAY_CERT_FILE":      "/etc/loop-runtime/cell-gateway/tls.crt",
		"LOOP_RUNTIME_CELL_GATEWAY_KEY_FILE":       "/etc/loop-runtime/cell-gateway/tls.key",
		"LOOP_RUNTIME_CELL_GATEWAY_CLIENT_CA_FILE": "/etc/loop-runtime/cell-gateway/ca.crt",
		"LOOP_RUNTIME_CELL_GATEWAY_TRUST_DOMAIN":   "staging.getloopscale.com",
		// The results service writes the bucket infra-live creates for staging (run-outputs).
		"LOOP_RUNTIME_RUN_OUTPUTS_BUCKET": "loop-runtime-staging-run-outputs-000000000000",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	// The certificate is renewed in place: a subPath mount would never see the new files.
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	var mounted bool
	for _, c := range containers {
		mounts, _ := dig(c, "volumeMounts").([]any)
		for _, m := range mounts {
			if dig(m, "mountPath") == "/etc/loop-runtime/cell-gateway" {
				mounted = true
				if dig(m, "subPath") != nil {
					t.Error("the gateway's credentials are mounted with subPath, which a renewal never reaches")
				}
			}
		}
		ports, _ := dig(c, "ports").([]any)
		if dig(c, "name") == "api" && !slices.ContainsFunc(ports, func(p any) bool {
			return dig(p, "name") == "cell-gateway" && fmt.Sprint(dig(p, "containerPort")) == "8443"
		}) {
			t.Error("the api container names no cell-gateway port 8443")
		}
	}
	if !mounted {
		t.Error("nothing is mounted at /etc/loop-runtime/cell-gateway")
	}
	volumes, _ := dig(deployment, "spec", "template", "spec", "volumes").([]any)
	if !slices.ContainsFunc(volumes, func(v any) bool {
		return dig(v, "secret", "secretName") == "loop-runtime-cell-gateway-tls"
	}) {
		t.Error("no volume of Secret loop-runtime-cell-gateway-tls")
	}

	// The cells reach it through the core's nodes.
	svc := renderedObject(t, rendered, "Service", "loop-runtime-cell-gateway")
	if svc == nil {
		t.Fatal("no Service loop-runtime-cell-gateway")
	}
	if dig(svc, "spec", "type") != "NodePort" || fmt.Sprint(dig(svc, "spec", "ports", 0, "nodePort")) != "30843" ||
		fmt.Sprint(dig(svc, "spec", "ports", 0, "port")) != "8443" || dig(svc, "spec", "ports", 0, "targetPort") != "cell-gateway" {
		t.Errorf("the gateway Service is not NodePort 30843 to port cell-gateway: %v", dig(svc, "spec"))
	}
	if sel, pods := fmt.Sprint(dig(svc, "spec", "selector")), fmt.Sprint(dig(deployment, "spec", "selector", "matchLabels")); sel != pods {
		t.Errorf("the gateway Service selects %s, not the API's pods %s", sel, pods)
	}

	issuer := renderedObject(t, rendered, "Issuer", "loop-runtime-cell-gateway")
	if issuer == nil {
		t.Fatal("no Issuer loop-runtime-cell-gateway")
	}
	for path, want := range map[string]string{
		"server":    "https://openbao.secrets-system.svc.cluster.local:8200",
		"path":      "pki-delivery/sign/cell-gateway",
		"mountPath": "/v1/auth/jwt-core",
		"role":      "cell-gateway",
		"account":   "loop-runtime-cell-gateway-issuer",
		"caSecret":  "openbao-ca",
	} {
		var got any
		switch path {
		case "server", "path":
			got = dig(issuer, "spec", "vault", path)
		case "mountPath", "role":
			got = dig(issuer, "spec", "vault", "auth", "kubernetes", path)
		case "account":
			got = dig(issuer, "spec", "vault", "auth", "kubernetes", "serviceAccountRef", "name")
		case "caSecret":
			got = dig(issuer, "spec", "vault", "caBundleSecretRef", "name")
		}
		if got != want {
			t.Errorf("Issuer %s = %v, want %s", path, got, want)
		}
	}

	cert := renderedObject(t, rendered, "Certificate", "loop-runtime-cell-gateway")
	if cert == nil {
		t.Fatal("no Certificate loop-runtime-cell-gateway")
	}
	if dig(cert, "spec", "secretName") != "loop-runtime-cell-gateway-tls" || dig(cert, "spec", "issuerRef", "name") != "loop-runtime-cell-gateway" ||
		dig(cert, "spec", "issuerRef", "kind") != "Issuer" {
		t.Errorf("the Certificate does not write loop-runtime-cell-gateway-tls from its Issuer: %v", dig(cert, "spec"))
	}
	names, _ := dig(cert, "spec", "dnsNames").([]any)
	if fmt.Sprint(names) != "[loop-runtime-cell-gateway.loop-runtime-system.svc loop-runtime-cell-gateway.loop-runtime-system.svc.cluster.local]" {
		t.Errorf("dnsNames = %v, want the gateway Service's two names, which pki-delivery's role signs alone", names)
	}
	if usages, _ := dig(cert, "spec", "usages").([]any); !slices.Contains(usages, any("server auth")) || slices.Contains(usages, any("client auth")) {
		t.Errorf("usages = %v, want server auth and no client auth", usages)
	}
	if dig(cert, "spec", "privateKey", "rotationPolicy") != "Always" {
		t.Error("a renewal keeps the old key")
	}

	// cert-manager asks the API server for a token of the issuer's service account, and
	// nothing else may.
	if renderedObject(t, rendered, "ServiceAccount", "loop-runtime-cell-gateway-issuer") == nil {
		t.Error("no ServiceAccount loop-runtime-cell-gateway-issuer")
	}
	role := renderedObject(t, rendered, "Role", "loop-runtime-cell-gateway-issuer-token")
	rules, _ := dig(role, "rules").([]any)
	if len(rules) != 1 || fmt.Sprint(dig(rules[0], "resources")) != "[serviceaccounts/token]" ||
		fmt.Sprint(dig(rules[0], "verbs")) != "[create]" || fmt.Sprint(dig(rules[0], "resourceNames")) != "[loop-runtime-cell-gateway-issuer]" {
		t.Errorf("the token Role is not create on that one account's token: %v", rules)
	}
	binding := renderedObject(t, rendered, "RoleBinding", "loop-runtime-cell-gateway-issuer-token")
	if dig(binding, "subjects", 0, "name") != "cert-manager" || dig(binding, "subjects", 0, "namespace") != "cert-manager" {
		t.Errorf("the token Role is not bound to cert-manager: %v", dig(binding, "subjects"))
	}
	if dig(binding, "roleRef", "kind") != "Role" || dig(binding, "roleRef", "name") != "loop-runtime-cell-gateway-issuer-token" {
		t.Errorf("the binding grants %v, not the token Role", dig(binding, "roleRef"))
	}

	// Staging's API has no NetworkPolicy (values-bootstrap.yaml): the gateway adds none, which
	// would isolate the API's pods and shut every other port.
	if renderedObject(t, rendered, "NetworkPolicy", "loop-runtime-cell-gateway") != nil {
		t.Error("the gateway renders a NetworkPolicy where the API has none")
	}
}

// Where the API's pods are isolated, the gateway's port is open to the peers named, and only
// on that port.
// The gateway's process runs the results service of workflow runs, which the API refuses to
// start without its bucket: a render without one fails here instead of in a crash loop.
func TestTheCellGatewayNeedsTheBucketOfRunOutputs(t *testing.T) {
	values := map[string]string{"cellGateway.enabled": "true", "cellGateway.trustDomain": "example.test", "cellGateway.from[0].ipBlock.cidr": "10.40.0.0/16"}
	if _, err := renderChartE(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", values); err == nil || !strings.Contains(err.Error(), "cellGateway.runOutputs.bucket") {
		t.Errorf("the gateway on without cellGateway.runOutputs.bucket: %v, want a render that names it", err)
	}
	values["cellGateway.runOutputs.bucket"] = "run-outputs"
	values["cellGateway.runOutputs.maxBytes"] = "1048576"
	out := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", values)
	env := envOf(t, renderedObject(t, out, "Deployment", "loop-runtime-api"))
	if env["LOOP_RUNTIME_RUN_OUTPUTS_BUCKET"] != "run-outputs" || env["LOOP_RUNTIME_RUN_OUTPUT_MAX_BYTES"] != "1048576" {
		t.Errorf("the API's env names bucket %q and max bytes %q, want run-outputs and 1048576",
			env["LOOP_RUNTIME_RUN_OUTPUTS_BUCKET"], env["LOOP_RUNTIME_RUN_OUTPUT_MAX_BYTES"])
	}
}

func TestTheCellGatewayPortIsOpenWhereTheAPIIsIsolated(t *testing.T) {
	values := map[string]string{
		"cellGateway.enabled": "true", "cellGateway.trustDomain": "example.test", "cellGateway.runOutputs.bucket": "run-outputs",
		"cellGateway.from[0].ipBlock.cidr": "10.40.0.0/16", "networkPolicy.enabled": "true",
	}
	out := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", values)
	policy := renderedObject(t, out, "NetworkPolicy", "loop-runtime-cell-gateway")
	if policy == nil {
		t.Fatalf("no NetworkPolicy loop-runtime-cell-gateway:\n%s", out)
	}
	rules, _ := dig(policy, "spec", "ingress").([]any)
	if len(rules) != 1 || fmt.Sprint(dig(rules[0], "ports", 0, "port")) != "8443" || dig(rules[0], "from", 0, "ipBlock", "cidr") != "10.40.0.0/16" {
		t.Errorf("the gateway's policy is not port 8443 from 10.40.0.0/16: %v", rules)
	}
	deployment := renderedObject(t, out, "Deployment", "loop-runtime-api")
	if sel, pods := fmt.Sprint(dig(policy, "spec", "podSelector", "matchLabels")), fmt.Sprint(dig(deployment, "spec", "selector", "matchLabels")); sel != pods {
		t.Errorf("the gateway's policy selects %s, not the API's pods %s", sel, pods)
	}
	delete(values, "cellGateway.from[0].ipBlock.cidr")
	if _, err := renderChartE(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", values); err == nil {
		t.Error("an isolated API with the gateway on and no peers named renders, and nothing reaches the gateway")
	}
}
