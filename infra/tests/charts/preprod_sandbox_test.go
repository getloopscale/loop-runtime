// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strings"
	"testing"
)

// LoopSandbox in preprod (#549): the chart of getloopscale/loop-sandbox on cell-0's KVM node,
// with its microVMs' files from an image, its secrets from the platform secret, and an
// internal load balancer the console and the MCP server on core reach it through.

const preprodSandboxURL = "https://sandbox.preprod.getloopscale.com"

func TestPreprodRunsLoopSandboxOnTheKVMNodeOfCell0(t *testing.T) {
	v := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "preprod", "loopsandbox", preprodOutputs...)

	if got := dig(v, "driver"); got != "firecracker" {
		t.Errorf("driver = %v, want firecracker", got)
	}
	// The label and the taint of infra-live's sandbox node group.
	if got := dig(v, "firecracker", "nodeSelector", "loopscale.dev/sandbox"); got != "firecracker" {
		t.Errorf("nodeSelector loopscale.dev/sandbox = %v, want firecracker", got)
	}
	toleration := dig(v, "firecracker", "tolerations", 0)
	if dig(toleration, "key") != "loopsandbox" || dig(toleration, "value") != "firecracker" || dig(toleration, "effect") != "NoSchedule" {
		t.Errorf("toleration = %v, want the taint loopsandbox=firecracker:NoSchedule", toleration)
	}

	tag, _ := dig(v, "image", "tag").(string)
	if len(tag) != 40 || dig(v, "image", "repository") != preprodRegistry+"loopsandbox" {
		t.Errorf("image = %v:%v, want the ECR repository at a full commit SHA", dig(v, "image", "repository"), tag)
	}
	// The root filesystem carries the agent of its commit, so both images move together.
	if got := dig(v, "firecracker", "assetsImage"); got != preprodRegistry+"loopsandbox-firecracker:"+tag {
		t.Errorf("firecracker.assetsImage = %v, want loopsandbox-firecracker at the API's tag %s", got, tag)
	}

	if got := dig(v, "firecracker", "snapshotStore", "bucket"); got != "loop-runtime-preprod-sandbox-snapshots-697741969364" {
		t.Errorf("snapshot bucket = %v", got)
	}
	if got := dig(v, "serviceAccount", "annotations", "eks.amazonaws.com/role-arn"); got != "arn:aws:iam::697741969364:role/loop-runtime-preprod-cell-0-loopsandbox" {
		t.Errorf("role = %v", got)
	}
	// infra-live trusts loop-runtime-sandbox:loopsandbox-api.
	if dig(v, "serviceAccount", "create") != true || dig(v, "serviceAccount", "name") != "loopsandbox-api" {
		t.Errorf("serviceAccount = %v, want the chart to create loopsandbox-api", dig(v, "serviceAccount"))
	}
	if dig(v, "auth", "mode") != "gateway" {
		t.Errorf("auth.mode = %v; the console signs its requests and the API must ask for the signature", dig(v, "auth", "mode"))
	}
	if got := dig(v, "postgres", "storage", "size"); got == nil || got == "" {
		t.Error("PostgreSQL has no volume: a restart of its pod would lose every sandbox record")
	}
}

func TestPreprodSandboxLoadBalancerIsInternalAndNamed(t *testing.T) {
	v := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "preprod", "loopsandbox", preprodOutputs...)
	if got := dig(v, "ingress", "host"); "https://"+strings.TrimSpace(toString(got)) != preprodSandboxURL {
		t.Errorf("ingress.host = %v, want the host of %s", got, preprodSandboxURL)
	}
	annotations, _ := dig(v, "ingress", "annotations").(map[string]any)
	for key, want := range map[string]string{
		"alb.ingress.kubernetes.io/scheme":          "internal",
		"alb.ingress.kubernetes.io/target-type":     "ip",
		"alb.ingress.kubernetes.io/tags":            "loopscale:edge=sandbox",
		"alb.ingress.kubernetes.io/certificate-arn": preprodOriginCertARN,
		"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTPS": 443}]`,
		"alb.ingress.kubernetes.io/inbound-cidrs":   "10.50.0.0/16",
	} {
		if got := annotations[key]; got != want {
			t.Errorf("%s = %v, want %s", key, got, want)
		}
	}

	console := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-console", preprodOutputs...)
	if got := dig(console, "config", "sandboxApiUrl"); got != preprodSandboxURL {
		t.Errorf("loop-console config.sandboxApiUrl = %v, want %s", got, preprodSandboxURL)
	}
	mcp := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-mcp", preprodOutputs...)
	if got := dig(mcp, "sandboxUrl"); got != preprodSandboxURL {
		t.Errorf("loop-runtime-mcp sandboxUrl = %v, want %s", got, preprodSandboxURL)
	}
}

// The chart's default is a Docker Hub tag. Docker Hub limits anonymous pulls per address, and
// the nodes of preprod share a NAT address; a tag also moves between two installs.
func TestPreprodSandboxPostgresImageIsPinnedOnTheMirror(t *testing.T) {
	v := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "preprod", "loopsandbox", preprodOutputs...)
	image := toString(dig(v, "postgres", "image"))
	if !regexp.MustCompile(`^mirror\.gcr\.io/library/postgres:16-alpine@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("postgres.image = %q, want PostgreSQL 16, the chart's version, on mirror.gcr.io by digest", image)
	}
}

// Every Secret the release names is written by the aws-secrets-manager release of the same
// cell, with the key the release reads.
func TestPreprodSandboxSecretsComeFromThePlatformSecret(t *testing.T) {
	v := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "preprod", "loopsandbox", preprodOutputs...)
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "preprod", "aws-secrets-manager", "infra/helm/aws-secrets-manager", preprodOutputs...)

	for _, want := range []struct {
		secret, key any
		properties  []string
	}{
		{dig(v, "postgres", "existingSecret"), "password", []string{"loopsandbox-db-password"}},
		{dig(v, "firecracker", "snapshotKey", "existingSecret"), dig(v, "firecracker", "snapshotKey", "key"), []string{"loopsandbox-snapshot-key"}},
		{dig(v, "secretsKey", "existingSecret"), dig(v, "secretsKey", "key"), []string{"loopsandbox-secrets-key"}},
		// loop-console and the platform MCP server sign with a key each.
		{dig(v, "auth", "gateway", "publicKeys", "existingSecret"), dig(v, "auth", "gateway", "publicKeys", "key"),
			[]string{"service-auth-ed25519-public-key", "service-auth-mcp-ed25519-public-key"}},
	} {
		es := renderedObject(t, rendered, "ExternalSecret", toString(want.secret))
		if es == nil {
			t.Errorf("no ExternalSecret writes the Secret %v", want.secret)
			continue
		}
		if got := dig(es, "metadata", "namespace"); got != "loop-runtime-sandbox" {
			t.Errorf("%v is in namespace %v, want loop-runtime-sandbox", want.secret, got)
		}
		template, _ := dig(es, "spec", "target", "template", "data").(map[string]any)
		expression := toString(template[toString(want.key)])
		names := map[string]string{}
		data, _ := dig(es, "spec", "data").([]any)
		for _, d := range data {
			if dig(d, "remoteRef", "key") != "loop-runtime/preprod/platform" {
				t.Errorf("%v reads %v, want the platform secret", want.secret, dig(d, "remoteRef", "key"))
			}
			names[toString(dig(d, "remoteRef", "property"))] = toString(dig(d, "secretKey"))
		}
		for _, property := range want.properties {
			if names[property] == "" || !strings.Contains(expression, "."+names[property]+" ") {
				t.Errorf("%v: entry %v = %q does not carry %s", want.secret, want.key, expression, property)
			}
		}
	}
}

// The other cell has no KVM node.
func TestPreprodSandboxIsOnCell0Alone(t *testing.T) {
	releases := preprodAllValues(t, "cell.helmfile.yaml.gotmpl", preprodOutputsForCell("cell-1")...)
	if _, ok := releases["loop-runtime-sandbox/loopsandbox"]; ok {
		t.Error("cell-1 installs LoopSandbox, and it has no KVM node")
	}
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "preprod", "aws-secrets-manager", "infra/helm/aws-secrets-manager", preprodOutputsForCell("cell-1")...)
	if strings.Contains(rendered, "loopsandbox") {
		t.Error("cell-1 gets LoopSandbox's secrets")
	}
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}
