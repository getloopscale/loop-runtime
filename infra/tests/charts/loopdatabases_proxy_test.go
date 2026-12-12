// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// loopdatabases-proxy is the database proxy on the tenants' public PostgreSQL entry
// (getloopscale/loop-databases#5). It learns the client's address from a PROXY protocol v2
// header, checks it against the database's network access and only then hands the
// connection to the cluster's pooler.

import (
	"strings"
	"testing"
)

const proxyValues = `
image:
  repository: registry.example.test/loopdatabases
  tag: "test"
publicHost: db.example.test
tlsSecret: tenant-postgres-public-tls
upstreams:
  - cluster: tenant-postgres-1
    host: tenant-postgres-1-pooler.loop-runtime-tenant-databases.svc.cluster.local
    port: 5432
    servername: db.example.test
trustedPeers: ["10.40.0.1/32"]
service:
  nodePort: 30545
  healthNodePort: 30546
externalSecret:
  store: platform-secrets
  remoteKey: loop-runtime/platform
`

func renderProxy(t *testing.T, values string) []workloadDoc {
	t.Helper()
	out := renderChart(t, uniqueChart(t, "loopdatabases-proxy"), "loopdatabases-proxy", nil, writeValues(t, values))
	return parseDocs(t, out)
}

func proxyDoc(t *testing.T, docs []workloadDoc, kind string) string {
	t.Helper()
	for _, d := range docs {
		if d.obj.Kind == kind {
			return d.raw
		}
	}
	t.Fatalf("the chart renders no %s", kind)
	return ""
}

// The proxy believes a PROXY header only from the balancer, and the balancer's address is what
// the pod sees only when the Service does not SNAT on the way in.
func TestProxyTrustsOnlyTheBalancerAndKeepsItsAddress(t *testing.T) {
	docs := renderProxy(t, proxyValues)
	wantAll(t, "the Deployment", proxyDoc(t, docs, "Deployment"),
		"name: LOOPDATABASES_PROXY_PROTOCOL\n              value: \"v2\"",
		"name: LOOPDATABASES_PROXY_TRUSTED_PEERS\n              value: \"10.40.0.1/32\"",
	)
	wantAll(t, "the Service", proxyDoc(t, docs, "Service"),
		"externalTrafficPolicy: Local",
		"nodePort: 30545",
		"nodePort: 30546",
	)
}

// Without the balancer's addresses any client could write its own PROXY header and claim an
// allowed address, so the chart refuses to render.
func TestProxyRefusesProxyProtocolWithoutTrustedPeers(t *testing.T) {
	values := strings.Replace(proxyValues, `trustedPeers: ["10.40.0.1/32"]`, "trustedPeers: []", 1)
	_, err := renderChartE(t, uniqueChart(t, "loopdatabases-proxy"), "loopdatabases-proxy", nil, writeValues(t, values))
	if err == nil || !strings.Contains(err.Error(), "trustedPeers is required") {
		t.Fatalf("render with v2 and no trusted peers: want the trustedPeers refusal, got %v", err)
	}
}

// A proxy with no pooler to hand connections to would accept and then fail every one.
func TestProxyRefusesToRenderWithoutUpstreams(t *testing.T) {
	values := strings.Replace(proxyValues, "upstreams:\n  - cluster:", "unused:\n  - cluster:", 1)
	_, err := renderChartE(t, uniqueChart(t, "loopdatabases-proxy"), "loopdatabases-proxy", nil, writeValues(t, values))
	if err == nil || !strings.Contains(err.Error(), "upstreams must list") {
		t.Fatalf("render without upstreams: want the upstreams refusal, got %v", err)
	}
}

// The proxy reads the upstream list as JSON and the API key from the platform secret.
func TestProxyGetsItsUpstreamsAndKey(t *testing.T) {
	docs := renderProxy(t, proxyValues)
	wantAll(t, "the Deployment", proxyDoc(t, docs, "Deployment"),
		`command: ["node", "packages/proxy/dist/main.js"]`,
		// The JSON sits in a quoted YAML string, so its quotes come escaped.
		`\"cluster\":\"tenant-postgres-1\"`,
		`\"servername\":\"db.example.test\"`,
		"name: loopdatabases-proxy\n                  key: proxy-key",
		"secretName: tenant-postgres-public-tls",
		"readOnlyRootFilesystem: true",
	)
	wantAll(t, "the ExternalSecret", proxyDoc(t, docs, "ExternalSecret"),
		"name: platform-secrets",
		"key: loop-runtime/platform",
		"property: loopdatabases-proxy-key",
	)
}

// A rollout never takes both replicas, so a client always has a proxy to reconnect to.
func TestProxyKeepsAReplicaThroughDisruptions(t *testing.T) {
	wantAll(t, "the PodDisruptionBudget", proxyDoc(t, renderProxy(t, proxyValues), "PodDisruptionBudget"), "minAvailable: 1")
}

// The replicas share the count of sessions per database (loop-runtime#354) through Valkey: its
// address, the AUTH token from a Secret and, where the server's certificate is not publicly
// trusted, the authority from a ConfigMap.
func TestProxySharesItsSessionCountThroughTheStore(t *testing.T) {
	values := proxyValues + `
maxConnectionsPerDatabase: 40
store:
  host: 172.29.0.1
  port: 6379
  passwordSecret:
    name: loopdatabases-proxy-store
    key: token
  caConfigMap:
    name: loopdatabases-proxy-emulator-ca
    key: ca.pem
`
	wantAll(t, "the Deployment", proxyDoc(t, renderProxy(t, values), "Deployment"),
		"name: LOOPDATABASES_PROXY_MAX_CONNECTIONS_PER_DATABASE\n              value: \"40\"",
		"name: LOOPDATABASES_PROXY_VALKEY_HOST\n              value: \"172.29.0.1\"",
		"name: LOOPDATABASES_PROXY_VALKEY_PORT\n              value: \"6379\"",
		"name: LOOPDATABASES_PROXY_VALKEY_TLS\n              value: \"true\"",
		"name: LOOPDATABASES_PROXY_VALKEY_PASSWORD\n              valueFrom:\n                secretKeyRef:\n                  name: loopdatabases-proxy-store\n                  key: token",
		"name: LOOPDATABASES_PROXY_VALKEY_CA_FILE\n              value: /etc/loopdatabases-proxy/store-ca/ca.pem",
		"mountPath: /etc/loopdatabases-proxy/store-ca",
		"name: loopdatabases-proxy-emulator-ca",
	)
}

// Without a store each replica counts its own sessions, under the image's default limit.
func TestProxyWithoutAStoreSetsNoValkey(t *testing.T) {
	deployment := proxyDoc(t, renderProxy(t, proxyValues), "Deployment")
	for _, absent := range []string{"LOOPDATABASES_PROXY_VALKEY_", "LOOPDATABASES_PROXY_MAX_CONNECTIONS_PER_DATABASE", "store-ca"} {
		if strings.Contains(deployment, absent) {
			t.Errorf("the Deployment sets %s with no store or limit configured:\n%s", absent, deployment)
		}
	}
}
