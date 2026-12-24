// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// preprod is production's stack on real AWS (account 697741969364, us-east-1), built and
// destroyed for a test window (getloopscale/loop-runtime#68). These tests hold what makes it
// differ from staging, which runs the same charts on the AWS emulator: images come from ECR
// with the node role, nothing points at the emulator, volumes use the EBS CSI driver's
// class, and every load balancer is tagged so infra-live can name it and the teardown can
// find it.

const (
	preprodRegistry           = "697741969364.dkr.ecr.us-east-1.amazonaws.com/"
	preprodConsoleCertARN     = "arn:aws:acm:us-east-1:697741969364:certificate/11111111-1111-1111-1111-111111111111"
	preprodOriginCertARN      = "arn:aws:acm:us-east-1:697741969364:certificate/22222222-2222-2222-2222-222222222222"
	preprodSecretFetchCertARN = "arn:aws:acm:us-east-1:697741969364:certificate/33333333-3333-3333-3333-333333333333"
)

// What a preprod sync exports: the infra-live outputs, the ACM certificates infra-live
// issues, and the names read from the clusters between syncs. Dummy values in the shapes
// AWS gives them; the tests check what the templates do with them.
var preprodOutputs = []string{
	"LOOP_RUNTIME_DB_HOST=loop-runtime-preprod.cluster-test.us-east-1.rds.amazonaws.com",
	"LOOP_RUNTIME_DB_PORT=5432",
	"LOOP_RUNTIME_DB_NAME=loop_runtime",
	"LOOP_RUNTIME_DB_MASTER_SECRET=arn:aws:secretsmanager:us-east-1:697741969364:secret:rds!db-test",
	"LOOP_RUNTIME_CACHE_HOST=master.loop-runtime-preprod.test.use1.cache.amazonaws.com",
	"LOOP_RUNTIME_CACHE_PORT=6379",
	"LOOP_RUNTIME_CACHE_AUTH_SECRET=arn:aws:secretsmanager:us-east-1:697741969364:secret:loop-runtime-preprod/valkey-auth-token-test",
	"LOOP_RUNTIME_VPC_ID=vpc-test",
	"LOOP_RUNTIME_CELL_CONTEXT=loop-runtime-preprod-cell-0",
	"LOOP_RUNTIME_EDGE_KVS_ARN=arn:aws:cloudfront::697741969364:key-value-store/edge-routes-test",
	"LOOP_RUNTIME_CONSOLE_CERTIFICATE_ARN=" + preprodConsoleCertARN,
	"LOOP_RUNTIME_ORIGIN_CERTIFICATE_ARN=" + preprodOriginCertARN,
	"LOOP_RUNTIME_CORE_API_INTERNAL_CERTIFICATE_ARN=" + preprodSecretFetchCertARN,
	"LOOP_RUNTIME_CORE_API_INTERNAL_URL=https://secret-fetch.internal.preprod.getloopscale.com",
	"LOOP_RUNTIME_LOKI_ALB_DNS_NAME=internal-loki-test.us-east-1.elb.amazonaws.com",
	"LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=internal-metrics-store-test.us-east-1.elb.amazonaws.com",
	"LOOP_RUNTIME_CELL_ORIGINS=cell-0=origin-cell-0.preprod.getloopscale.app,cell-1=origin-cell-1.preprod.getloopscale.app",
	"LOOP_RUNTIME_GITHUB_APP_SLUG=loopscale-preprod-test",
	"LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY=" + stagingServiceAuthPublicKey,
	"LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY=" + stagingServiceAuthMCPPublicKey,
	"OPENBAO_AWS_KMS_KEY_ID=arn:aws:kms:us-east-1:697741969364:key/test",
	"LOOP_RUNTIME_AUTOSCALING=" + preprodAutoscaling,
	"LOOP_RUNTIME_REGISTRY_ENDPOINT_ADDRESSES=" + preprodRegistryEndpointAddresses,
}

// preprodRegistryEndpointAddresses are the private addresses of the VPC's ecr.api and ecr.dkr
// endpoints, one per zone each, as infra-live's networking/vpc hands them.
const preprodRegistryEndpointAddresses = "10.60.10.21,10.60.11.21,10.60.10.22,10.60.11.22"

// preprodOutputsForCell is preprodOutputs synced against another cell's context.
func preprodOutputsForCell(cell string) []string {
	out := make([]string, 0, len(preprodOutputs))
	for _, kv := range preprodOutputs {
		if strings.HasPrefix(kv, "LOOP_RUNTIME_CELL_CONTEXT=") {
			kv = "LOOP_RUNTIME_CELL_CONTEXT=loop-runtime-preprod-" + cell
		}
		out = append(out, kv)
	}
	return out
}

// preprodAllValues returns the merged values Helmfile hands to every release of one
// helmfile, keyed by namespace/name. write-values needs no network, so remote charts are
// covered as well as local ones.
func preprodAllValues(t *testing.T, helmfile string, extraEnv ...string) map[string]map[string]any {
	t.Helper()
	return helmfileAllValues(t, helmfile, "preprod", extraEnv...)
}

// helmfileAllValues is preprodAllValues for any environment.
func helmfileAllValues(t *testing.T, helmfile, env string, extraEnv ...string) map[string]map[string]any {
	t.Helper()
	dir := t.TempDir()
	helmfileRun(t, extraEnv,
		"-f", "infra/helmfile/"+helmfile, "-e", env,
		"--output-file-template", filepath.Join(dir, "{{ .Release.Namespace }}__{{ .Release.Name }}.yaml"), "write-values")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the values helmfile wrote: %v", err)
	}
	all := map[string]map[string]any{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(b, &values); err != nil {
			t.Fatalf("decode %s: %v", e.Name(), err)
		}
		all[strings.Replace(strings.TrimSuffix(e.Name(), ".yaml"), "__", "/", 1)] = values
	}
	if len(all) == 0 {
		t.Fatalf("helmfile wrote no values for %s/%s; the assertions would pass vacuously", env, helmfile)
	}
	return all
}

// yamlStrings yields every string in a decoded YAML tree, keys included.
func yamlStrings(node any, visit func(string)) {
	switch v := node.(type) {
	case string:
		visit(v)
	case map[string]any:
		for k, child := range v {
			visit(k)
			yamlStrings(child, visit)
		}
	case []any:
		for _, child := range v {
			yamlStrings(child, visit)
		}
	}
}

// Nodes pull platform images from ECR with their node role. No release names the GHCR pull
// Secret staging needs for its private images, no image comes from the GHCR org, and
// nothing points at the AWS emulator's address.
func TestPreprodPullsPlatformImagesFromECRWithoutAPullSecret(t *testing.T) {
	helmfiles := map[string][]string{
		"core.helmfile.yaml.gotmpl":    preprodOutputs,
		"build.helmfile.yaml.gotmpl":   preprodOutputs,
		"cell.helmfile.yaml.gotmpl":    preprodOutputs,
		"secrets.helmfile.yaml.gotmpl": preprodOutputs,
	}
	for helmfile, env := range helmfiles {
		t.Run(helmfile, func(t *testing.T) {
			for release, values := range preprodAllValues(t, helmfile, env...) {
				yamlStrings(values, func(s string) {
					for _, banned := range []string{"ghcr-pull", "ghcr.io/getloopscale", "172.29.0.1", "_aws/elasticloadbalancing"} {
						if strings.Contains(s, banned) {
							t.Errorf("%s: value %q contains %q; preprod pulls from ECR with the node role and has no emulator", release, s, banned)
						}
					}
				})
			}
		})
	}

	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", preprodOutputs...)
	if got := dig(api, "global", "registry"); got != strings.TrimSuffix(preprodRegistry, "/") {
		t.Errorf("loop-runtime-api global.registry = %v, want %s", got, strings.TrimSuffix(preprodRegistry, "/"))
	}
	if got := dig(api, "config", "registryUrl"); got != preprodRegistry+"loop-runtime-preprod-tenants" {
		t.Errorf("loop-runtime-api config.registryUrl = %v, want the preprod tenant prefix in ECR", got)
	}
}

// The environment file itself carries no emulator block and no pull Secret.
func TestPreprodEnvironmentHasNoEmulatorShims(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments", "preprod.yaml"))
	if err != nil {
		t.Fatalf("read environments/preprod.yaml: %v", err)
	}
	var env map[string]any
	if err := yaml.Unmarshal(b, &env); err != nil {
		t.Fatalf("decode environments/preprod.yaml: %v", err)
	}
	if _, ok := env["emulator"]; ok {
		t.Error("environments/preprod.yaml declares an emulator block")
	}
	if got := dig(env, "aws", "imagePullSecret"); got != nil {
		t.Errorf("environments/preprod.yaml sets aws.imagePullSecret = %v; nodes pull from ECR with their role", got)
	}
}

// Every cluster's Load Balancer Controller names its own cluster and tags each load
// balancer with the environment, which the teardown sweep looks for.
func TestPreprodLoadBalancerControllersTagTheEnvironment(t *testing.T) {
	cases := []struct {
		helmfile, cluster string
		env               []string
	}{
		{"core.helmfile.yaml.gotmpl", "core", preprodOutputs},
		{"build.helmfile.yaml.gotmpl", "build", preprodOutputs},
		{"cell.helmfile.yaml.gotmpl", "cell-0", preprodOutputsForCell("cell-0")},
		{"cell.helmfile.yaml.gotmpl", "cell-1", preprodOutputsForCell("cell-1")},
	}
	for _, c := range cases {
		t.Run(c.cluster, func(t *testing.T) {
			values := helmfileValues(t, c.helmfile, "preprod", "aws-load-balancer-controller", c.env...)
			if got := values["clusterName"]; got != "loop-runtime-preprod-"+c.cluster {
				t.Errorf("clusterName = %v, want loop-runtime-preprod-%s", got, c.cluster)
			}
			tags, _ := values["defaultTags"].(map[string]any)
			if got := tags["loopscale:env"]; got != "preprod" {
				t.Errorf("defaultTags[loopscale:env] = %v, want preprod (defaultTags = %v)", got, values["defaultTags"])
			}
			annotations, _ := dig(values, "serviceAccount", "annotations").(map[string]any)
			want := "arn:aws:iam::697741969364:role/loop-runtime-preprod-" + c.cluster + "-lb-controller"
			if got := annotations["eks.amazonaws.com/role-arn"]; got != want {
				t.Errorf("role-arn = %v, want %s", got, want)
			}
		})
	}
}

// edgeIngress returns the traefik-edge Ingress the traefik release declares.
func edgeIngress(t *testing.T, values map[string]any) map[string]any {
	t.Helper()
	objects, _ := values["extraObjects"].([]any)
	for _, object := range objects {
		if o, ok := object.(map[string]any); ok && o["kind"] == "Ingress" && dig(o, "metadata", "name") == "traefik-edge" {
			return o
		}
	}
	t.Fatal("traefik declares no Ingress traefik-edge")
	return nil
}

// The load balancers infra-live writes a DNS record for carry `loopscale:edge`, which
// infra-live looks them up by; the public ones serve HTTPS with the ACM certificate
// infra-live issued for their names.
func TestPreprodNamedLoadBalancersCarryTheEdgeTag(t *testing.T) {
	t.Run("core traefik-edge is the console entry", func(t *testing.T) {
		annotations, _ := dig(edgeIngress(t, helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "traefik", preprodOutputs...)), "metadata", "annotations").(map[string]any)
		if got := annotations["alb.ingress.kubernetes.io/tags"]; got != "loopscale:edge=console" {
			t.Errorf("tags = %v, want loopscale:edge=console", got)
		}
		if got := annotations["alb.ingress.kubernetes.io/certificate-arn"]; got != preprodConsoleCertARN {
			t.Errorf("certificate-arn = %v, want %s", got, preprodConsoleCertARN)
		}
		if got, _ := annotations["alb.ingress.kubernetes.io/listen-ports"].(string); !strings.Contains(got, `"HTTPS": 443`) {
			t.Errorf("listen-ports = %q, want an HTTPS 443 listener", got)
		}
	})

	t.Run("cell traefik-edge is the origin CloudFront forwards to", func(t *testing.T) {
		for _, cell := range []string{"cell-0", "cell-1"} {
			annotations, _ := dig(edgeIngress(t, helmfileValues(t, "cell.helmfile.yaml.gotmpl", "preprod", "traefik", preprodOutputsForCell(cell)...)), "metadata", "annotations").(map[string]any)
			if got := annotations["alb.ingress.kubernetes.io/tags"]; got != "loopscale:edge=origin" {
				t.Errorf("%s: tags = %v, want loopscale:edge=origin", cell, got)
			}
			if got := annotations["alb.ingress.kubernetes.io/certificate-arn"]; got != preprodOriginCertARN {
				t.Errorf("%s: certificate-arn = %v, want %s", cell, got, preprodOriginCertARN)
			}
		}
	})

	t.Run("core secret-fetch ALB", func(t *testing.T) {
		rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", "charts/loop-runtime-api", preprodOutputs...)
		ingress := renderedObject(t, rendered, "Ingress", "loop-runtime-api-secret-fetch")
		if ingress == nil {
			t.Fatal("loop-runtime-api renders no Ingress loop-runtime-api-secret-fetch")
		}
		annotations, _ := dig(ingress, "metadata", "annotations").(map[string]any)
		if got := annotations["alb.ingress.kubernetes.io/tags"]; got != "loopscale:edge=secret-fetch" {
			t.Errorf("tags = %v, want loopscale:edge=secret-fetch", got)
		}
		if got := annotations["alb.ingress.kubernetes.io/certificate-arn"]; got != preprodSecretFetchCertARN {
			t.Errorf("certificate-arn = %v, want %s", got, preprodSecretFetchCertARN)
		}
	})

	t.Run("core loop-edge NLB serves custom domains", func(t *testing.T) {
		rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-edge", "charts/loop-edge", preprodOutputs...)
		service := renderedObject(t, rendered, "Service", "loop-edge")
		if service == nil {
			t.Fatal("loop-edge renders no Service loop-edge")
		}
		if got := dig(service, "spec", "type"); got != "LoadBalancer" {
			t.Errorf("loop-edge Service type = %v, want LoadBalancer", got)
		}
		annotations, _ := dig(service, "metadata", "annotations").(map[string]any)
		if got := annotations["service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags"]; got != "loopscale:edge=custom-domains" {
			t.Errorf("additional-resource-tags = %v, want loopscale:edge=custom-domains", got)
		}
		if got := annotations["service.beta.kubernetes.io/aws-load-balancer-type"]; got != "external" {
			t.Errorf("aws-load-balancer-type = %v, want external (the chart's NLB default kept)", got)
		}
	})
}

// With a CPU limit the API is paused in the middle of a burst while its node is idle (#577),
// and a load round would measure the limit. The request still places it, and the memory limit
// still bounds it.
func TestPreprodAPIHasNoCPULimit(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", "charts/loop-runtime-api", preprodOutputs...)
	deployments := renderedObjectsOfKind(t, rendered, "Deployment")
	if len(deployments) != 1 {
		t.Fatalf("%d Deployments, want 1", len(deployments))
	}
	containers, _ := dig(deployments[0], "spec", "template", "spec", "containers").([]any)
	if len(containers) == 0 {
		t.Fatal("the Deployment has no container")
	}
	for _, c := range containers {
		if got := dig(c, "resources", "limits", "cpu"); got != nil {
			t.Errorf("container %v has CPU limit %v, want none", dig(c, "name"), got)
		}
		if dig(c, "resources", "requests", "cpu") == nil || dig(c, "resources", "limits", "memory") == nil {
			t.Errorf("container %v must keep its CPU request and its memory limit: %v", dig(c, "name"), dig(c, "resources"))
		}
	}
}
