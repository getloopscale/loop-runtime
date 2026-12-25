// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The values the post-Cleanroom seeds used to patch into live objects, proven to
// be rendered by `helmfile sync` instead.
//
// Until this file, five seeds edited what Helmfile L2 renders
// (principle_violations#67): `vault-cross-cluster-addr` and `vault-role-id-sync`
// set env on the loop-runtime-api Deployment, `loki-cross-cluster` rewrote the Promtail
// Secret, flipped the chart's `loki` Service to NodePort and set LOKI_URL,
// `patch-kratos` and `hydra-urls` rewrote the Ory ConfigMaps, and `broker` ran a
// `helm upgrade --install` of its own. Cluster state then depended on the order
// the seeds ran in rather than on the declared values, and the next sync could
// not tell a drift from a design.
//
// Each test below names the seed whose patch it replaces and asserts the value
// the patch used to write is now in the render. The seeds that patched are
// deleted; what a seed still does is write secret material into a Secret.
package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Where LOKI_URL points on the k3d topology: the build cluster's Loki, published
// on the build serverlb as host port 30120, reached from the core cluster through
// `host.k3d.internal` — the docker network gateway, which the setup networking
// step pins in the core CoreDNS (host_k3d_internal_canonical_test.go). The seed
// computed the same pair at runtime from `docker network inspect`.
const lokiCrossClusterURL = "http://host.k3d.internal:30120"

// The address the core cluster reaches the core serverlb at, from a cell: host port
// 13001 is published to loop-runtime-api's NodePort 30001 (infra/k3d/core-cluster.yaml).
// The broker seed recorded the core server-0 CONTAINER IP instead, which docker
// reassigns on every restart (loop-runtime-workspace#23).
const coreAPIFromCell = "http://host.k3d.internal:13001"

// The in-cluster push URL of a Promtail that runs next to its Loki.
const colocatedLokiPushURL = "http://loki.monitoring.svc.cluster.local:3100/loki/api/v1/push"

// helmfileCoreEnv is what the core helmfile's releases require to render at all. The
// database host is the managed database's, which every environment without the in-cluster
// postgresql release names (../../helm/gitea/values-database.yaml.gotmpl).
var helmfileCoreEnv = []string{"LOOP_RUNTIME_DB_PASSWORD=render-test", "LOOP_RUNTIME_DB_HOST=db.example"}

func configMapData(t *testing.T, rendered, name string) map[string]any {
	t.Helper()
	cm := renderedObject(t, rendered, "ConfigMap", name)
	if cm == nil {
		t.Fatalf("no ConfigMap %q in the render", name)
	}
	data, _ := cm["data"].(map[string]any)
	return data
}

func firstContainer(deploy map[string]any) map[string]any {
	c, _ := dig(deploy, "spec", "template", "spec", "containers", 0).(map[string]any)
	return c
}

func envFromNamesSecret(deploy map[string]any, secret string) bool {
	sources, _ := firstContainer(deploy)["envFrom"].([]any)
	for _, s := range sources {
		if dig(s, "secretRef", "name") == secret {
			return true
		}
	}
	return false
}

func envSetsName(deploy map[string]any, name string) bool {
	env, _ := firstContainer(deploy)["env"].([]any)
	for _, e := range env {
		if dig(e, "name") == name {
			return true
		}
	}
	return false
}

// The Tilt-owned loop-runtime-api renders its ConfigMap and Secret from the same chart with
// infra/tilt/loop-runtime-api-values.yaml, and the seeds patched that Deployment too. Its
// declared values must say what the seeds used to write.
func TestTiltLoopRuntimeAPIValuesDeclareTheSeededAddressesAndNoRoleID(t *testing.T) {
	values := filepath.Join(repoRoot(t), "infra/tilt/loop-runtime-api-values.yaml")
	rendered := renderChart(t, publishedChart(t, "loop-runtime-api"), "loop-runtime-api", nil, values)

	data := configMapData(t, rendered, "loop-runtime-api")
	if got := data["LOKI_URL"]; got != lokiCrossClusterURL {
		t.Errorf("Tilt LOKI_URL = %v, want %q", got, lokiCrossClusterURL)
	}
	secret := renderedObject(t, rendered, "Secret", "loop-runtime-api")
	for _, field := range []string{"data", "stringData"} {
		if v := dig(secret, field, "OPENBAO_VAULT_ROLE_ID"); v != nil {
			t.Errorf("the Tilt Secret carries a committed OPENBAO_VAULT_ROLE_ID (%s); the Tilt Deployment lists "+
				"Secret loop-runtime-api AFTER loop-runtime-openbao-approle in envFrom, so the stale literal wins", field)
		}
	}
}

// Replaces the `loki-cross-cluster` seed's Layer 2 (lokiEnsureNodePort flipping the
// chart's ClusterIP `loki` Service). The grafana/loki chart hard-codes that Service
// as ClusterIP, so the bridge is its own object, rendered through the chart's
// extraObjects on the cluster where Loki runs.
func TestBuildLokiPublishesTheCrossClusterNodePort(t *testing.T) {
	for _, env := range []string{"standalone-multi"} {
		t.Run(env, func(t *testing.T) {
			values := helmfileValues(t, "build.helmfile.yaml.gotmpl", env, "loki")
			objects, _ := values["extraObjects"].([]any)
			var bridge any
			for _, o := range objects {
				if dig(o, "kind") == "Service" && dig(o, "metadata", "name") == "loki-cross-cluster" {
					bridge = o
				}
			}
			if bridge == nil {
				t.Fatal("the loki release declares no Service loki-cross-cluster in extraObjects")
			}
			if got := dig(bridge, "spec", "type"); got != "NodePort" {
				t.Errorf("loki-cross-cluster type = %v, want NodePort", got)
			}
			port := dig(bridge, "spec", "ports", 0)
			if fmt.Sprint(dig(port, "nodePort")) != "30120" || fmt.Sprint(dig(port, "port")) != "3100" {
				t.Errorf("loki-cross-cluster port = %v, want port 3100 on nodePort 30120 (published by build-cluster.yaml)", port)
			}
			if got := dig(bridge, "spec", "selector", "app.kubernetes.io/component"); got != "single-binary" {
				t.Errorf("loki-cross-cluster selects component %v, want single-binary — the pod the loki chart runs here", got)
			}
		})
	}
}

// Replaces the `loki-cross-cluster` seed's Layer 1, which rewrote the build
// Promtail Secret's push URL to the in-cluster Service on the k3d topologies —
// the ones where the build cluster's Loki is the platform's Loki.
func TestBuildPromtailPushesToTheColocatedLoki(t *testing.T) {
	for _, env := range []string{"standalone-multi", "standalone-public"} {
		t.Run(env, func(t *testing.T) {
			values := helmfileValues(t, "build.helmfile.yaml.gotmpl", env, "promtail")
			if got := dig(values, "config", "clients", 0, "url"); got != colocatedLokiPushURL {
				t.Errorf("build Promtail pushes to %v, want %q — Loki runs in the same cluster", got, colocatedLokiPushURL)
			}
		})
	}
}

// Where the environment names a central Loki (prod), the build Promtail keeps
// pushing there: the colocated rule is a k3d topology fact and must not move prod.
func TestProdBuildPromtailKeepsTheCentralPushURL(t *testing.T) {
	values := helmfileValues(t, "build.helmfile.yaml.gotmpl", "prod", "promtail")
	const want = "http://loki.loop-runtime-platform.internal:3100/loki/api/v1/push" // environments/prod.yaml loki.pushUrl
	if got := dig(values, "config", "clients", 0, "url"); got != want {
		t.Errorf("prod build Promtail pushes to %v, want the central %q", got, want)
	}
}

// A cell has no Loki of its own: its Promtail keeps the environment's push URL.
// This pins the other half, so the build-only rule cannot leak onto the cells.
func TestCellPromtailKeepsTheEnvironmentPushURL(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "dev", "promtail", "LOOP_RUNTIME_CELL_CONTEXT=k3d-loop-runtime-cell-0")
	const want = "http://172.18.0.3:30094/loki/api/v1/push" // infra/helmfile/environments/dev.yaml loki.pushUrl
	if got := dig(values, "config", "clients", 0, "url"); got != want {
		t.Errorf("cell Promtail pushes to %v, want the environment's loki.pushUrl %q", got, want)
	}
}

// On the k3d cross-cluster topologies the only Loki runs in the build cluster,
// published on the host at crossCluster.lokiNodePort. A cell Promtail must push
// there: the environment's pushUrl named either an in-cluster Service the cell
// does not have (dev-public) or a container IP docker reassigns (standalone-*).
func TestK3dCellPromtailPushesToTheBuildLokiPublishedPort(t *testing.T) {
	for _, env := range []string{"standalone-public", "standalone-multi"} {
		t.Run(env, func(t *testing.T) {
			values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", env, "promtail", "LOOP_RUNTIME_CELL_CONTEXT=k3d-loop-runtime-cell-0")
			const want = "http://host.k3d.internal:30120/loki/api/v1/push" // crossCluster.lokiNodePort
			if got := dig(values, "config", "clients", 0, "url"); got != want {
				t.Errorf("cell Promtail pushes to %v, want the build Loki's published port %q", got, want)
			}
		})
	}
}

// The chart refuses a plaintext bearer outside dev-public; the seed got past that
// guard by always passing envName=dev-public. Helmfile passes the real environment,
// so the broker is rendered only where the environment opts in.
func TestSecretFetchBrokerIsNotRenderedOutsideDevPublic(t *testing.T) {
	for _, env := range []string{"standalone-multi", "standalone-public"} {
		t.Run(env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", env, "loop-runtime-broker",
				"infra/helm/loop-runtime-external-secrets", "LOOP_RUNTIME_CELL_CONTEXT=k3d-loop-runtime-cell-0")
			if stores := renderedObjectsOfKind(t, rendered, "ClusterSecretStore"); len(stores) != 0 {
				t.Errorf("%s renders the broker store; its chart forbids a plaintext bearer there", env)
			}
		})
	}
}

// dottedPath turns "a.b.0.c" into the dig path, reading digit-only segments as
// list indexes.
func dottedPath(path string) []any {
	var out []any
	for _, seg := range strings.Split(path, ".") {
		var idx int
		if _, err := fmt.Sscanf(seg, "%d", &idx); err == nil && fmt.Sprint(idx) == seg {
			out = append(out, idx)
			continue
		}
		out = append(out, seg)
	}
	return out
}

// The seeds whose patches this file replaces must not come back under the same
// names: the registry is the one place `loop-runtime-ops seed` looks them up.
func TestNoSeedEditsAnObjectHelmfileRenders(t *testing.T) {
	registry := mustRead(t, filepath.Join(repoRoot(t), "cmd/loop-runtime-ops/seed_wave1.go"))
	for _, ctor := range []string{
		"NewVaultCrossClusterAddrSeed", "NewLokiCrossClusterSeed", "NewPatchKratosSeed", "NewHydraURLsSeed",
	} {
		if strings.Contains(registry, ctor) {
			t.Errorf("seed_wave1.go still registers %s — its patch is rendered by helmfile now", ctor)
		}
	}
	chain := mustRead(t, filepath.Join(repoRoot(t), "infra/scripts/local/seed-post-cleanroom-all.sh"))
	for _, step := range []string{"seed patch-kratos", "seed hydra-urls", "seed vault-cross-cluster-addr", "seed loki-cross-cluster"} {
		if strings.Contains(chain, step) {
			t.Errorf("seed-post-cleanroom-all.sh still runs %q", step)
		}
	}
	if _, err := os.Stat(filepath.Join(repoRoot(t), "cmd/loop-runtime-ops/internal/seed/broker.go")); err == nil {
		broker := mustRead(t, filepath.Join(repoRoot(t), "cmd/loop-runtime-ops/internal/seed/broker.go"))
		if strings.Contains(broker, `"helm"`) {
			t.Error("the broker seed still executes helm — the loop-runtime-broker release belongs to the cell helmfile")
		}
	}
}
