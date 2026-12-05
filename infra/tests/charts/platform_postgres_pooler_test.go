// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// A cluster can put PgBouncer in front of its primary (the operator's Pooler). Clients
// then reach the pooler and only the pooler reaches PostgreSQL, so the number of server
// connections is the pooler's to bound whatever the number of clients.

const pooledPostgres = `
pooler:
  enabled: true
  instances: 2
  poolMode: session
  parameters:
    max_client_conn: "1000"
    max_db_connections: "10"
  clients:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: tenant-apps
`

func TestPlatformPostgres_WithoutAPoolerRendersNone(t *testing.T) {
	if poolers := renderedObjectsOfKind(t, renderPlatformPostgres(t, ""), "Pooler"); len(poolers) != 0 {
		t.Errorf("the chart renders %d Poolers with pooler.enabled unset, want none", len(poolers))
	}
}

func TestPlatformPostgres_PoolsConnectionsToThePrimary(t *testing.T) {
	pooler := renderedObject(t, renderPlatformPostgres(t, pooledPostgres), "Pooler", "platform-postgres-pooler")
	if pooler == nil {
		t.Fatal("the chart renders no Pooler named platform-postgres-pooler")
	}
	if got := dig(pooler, "spec", "cluster", "name"); got != "platform-postgres" {
		t.Errorf("the pooler serves cluster %v, want platform-postgres", got)
	}
	if got := dig(pooler, "spec", "type"); got != "rw" {
		t.Errorf("pooler type = %v, want rw: it fronts the primary", got)
	}
	if got := dig(pooler, "spec", "instances"); got != 2 {
		t.Errorf("pooler instances = %v, want 2", got)
	}
	if got := dig(pooler, "spec", "pgbouncer", "poolMode"); got != "session" {
		t.Errorf("poolMode = %v, want session", got)
	}
	if got := dig(pooler, "spec", "pgbouncer", "parameters", "max_db_connections"); got != "10" {
		t.Errorf("max_db_connections = %v, want the value set", got)
	}
}

// Measured on PgBouncer as the operator configures it: without this setting a client
// with sslmode=disable was served. An environment's parameters cannot turn it off.
func TestPlatformPostgres_ThePoolerRefusesClientsWithoutTLS(t *testing.T) {
	for name, values := range map[string]string{
		"no parameters":       "\npooler:\n  enabled: true\n",
		"other parameters":    pooledPostgres,
		"an attempt to relax": "\npooler:\n  enabled: true\n  parameters:\n    client_tls_sslmode: prefer\n",
	} {
		pooler := renderedObject(t, renderPlatformPostgres(t, values), "Pooler", "platform-postgres-pooler")
		if got := dig(pooler, "spec", "pgbouncer", "parameters", "client_tls_sslmode"); got != "require" {
			t.Errorf("%s: client_tls_sslmode = %v, want require", name, got)
		}
	}
}

func TestPlatformPostgres_AdmitsItsPoolerToPostgres(t *testing.T) {
	policy := renderedObject(t, renderPlatformPostgres(t, pooledPostgres), "NetworkPolicy", "platform-postgres")
	if !policyAdmits(policy, "cnpg.io/poolerName", "platform-postgres-pooler", 5432) {
		t.Error("the cluster's NetworkPolicy does not admit the pooler's pods on 5432")
	}
	unpooled := renderedObject(t, renderPlatformPostgres(t, ""), "NetworkPolicy", "platform-postgres")
	if policyAdmits(unpooled, "cnpg.io/poolerName", "platform-postgres-pooler", 5432) {
		t.Error("without a pooler the cluster's NetworkPolicy still admits pooler pods")
	}
}

func TestPlatformPostgres_ThePoolerAdmitsOnlyTheClientsNamed(t *testing.T) {
	policy := renderedObject(t, renderPlatformPostgres(t, pooledPostgres), "NetworkPolicy", "platform-postgres-pooler")
	if policy == nil {
		t.Fatal("the chart renders no NetworkPolicy for the pooler's pods")
	}
	if got := dig(policy, "spec", "podSelector", "matchLabels", "cnpg.io/poolerName"); got != "platform-postgres-pooler" {
		t.Errorf("the policy selects %v, want the pooler's pods", got)
	}
	rules, _ := dig(policy, "spec", "ingress").([]any)
	var onPostgres []any
	for _, rule := range rules {
		for _, port := range asSlice(dig(rule, "ports")) {
			if dig(port, "port") == 5432 {
				onPostgres = append(onPostgres, asSlice(dig(rule, "from"))...)
			}
		}
	}
	if len(onPostgres) != 1 || dig(onPostgres[0], "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "tenant-apps" {
		t.Errorf("peers admitted on 5432 = %v, want only the tenant-apps namespace", onPostgres)
	}
}

// No client named is no client admitted: an empty `from` in a NetworkPolicy rule would
// admit every peer, so the rule must not be rendered at all.
func TestPlatformPostgres_APoolerWithNoClientsAdmitsNoneOnPostgres(t *testing.T) {
	policy := renderedObject(t, renderPlatformPostgres(t, "\npooler:\n  enabled: true\n"), "NetworkPolicy", "platform-postgres-pooler")
	if policy == nil {
		t.Fatal("the chart renders no NetworkPolicy for the pooler's pods")
	}
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		for _, port := range asSlice(dig(rule, "ports")) {
			if dig(port, "port") == 5432 {
				t.Errorf("with no pooler.clients the policy still has a rule on 5432: %v", rule)
			}
		}
	}
}

// With no direct client labels, only the operator, the instances and the pooler reach
// PostgreSQL. An empty matchLabels would select every pod in the namespace.
func TestPlatformPostgres_NoDirectClientLabelsAdmitsNoPodOfTheNamespace(t *testing.T) {
	// Helm merges maps, so the default label is removed by name.
	raw := renderPlatformPostgres(t, "\nnetwork:\n  clientPodLabels:\n    app.kubernetes.io/part-of: null\n")
	policy := renderedObject(t, raw, "NetworkPolicy", "platform-postgres")
	if strings.Contains(raw, "part-of: loop-runtime-data-plane\n      ports") || policyAdmits(policy, "app.kubernetes.io/part-of", "loop-runtime-data-plane", 5432) {
		t.Error("the data-plane services are still admitted")
	}
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		for _, peer := range asSlice(dig(rule, "from")) {
			selector, isMap := dig(peer, "podSelector").(map[string]any)
			if !isMap {
				continue
			}
			if labels, _ := selector["matchLabels"].(map[string]any); len(labels) == 0 {
				t.Errorf("a rule admits every pod of the namespace: %v", rule)
			}
		}
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// policyAdmits reports whether a rule of policy admits pods labelled key=value on port.
func policyAdmits(policy map[string]any, key, value string, port int) bool {
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		onPort := false
		for _, p := range asSlice(dig(rule, "ports")) {
			if dig(p, "port") == port {
				onPort = true
			}
		}
		if !onPort {
			continue
		}
		for _, peer := range asSlice(dig(rule, "from")) {
			if dig(peer, "podSelector", "matchLabels", key) == value {
				return true
			}
		}
	}
	return false
}
