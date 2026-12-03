// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"testing"
)

// Customers connect to their databases from outside the platform at db.staging.getloopscale.app
// (getloopscale/loop-runtime#271). TLS runs from the client to PgBouncer: Traefik answers the
// Postgres STARTTLS request, routes on the SNI of the ClientHello and passes the TLS session
// through, so nothing travels in plaintext and the client can check the name with
// sslmode=verify-full against the public certificate PgBouncer presents.

const stagingDatabaseHost = "db.staging.getloopscale.app"

func TestStaging_TenantPoolerIsPublishedByTLSPassthroughOnTheDatabaseHost(t *testing.T) {
	route := renderedObject(t, renderStagingTenantPostgres(t), "IngressRouteTCP", "tenant-postgres-1-pooler-public")
	if route == nil {
		t.Fatal("tenant-postgres-1 renders no IngressRouteTCP for its pooler")
	}
	entryPoints := asSlice(dig(route, "spec", "entryPoints"))
	if len(entryPoints) != 1 || entryPoints[0] != "postgres" {
		t.Errorf("entryPoints = %v, want [postgres]", entryPoints)
	}
	routes := asSlice(dig(route, "spec", "routes"))
	if len(routes) != 1 {
		t.Fatalf("the route holds %d routes, want 1", len(routes))
	}
	if got := dig(routes[0], "match"); got != "HostSNI(`"+stagingDatabaseHost+"`)" {
		t.Errorf("match = %v, want HostSNI on %s only", got, stagingDatabaseHost)
	}
	services := asSlice(dig(routes[0], "services"))
	if len(services) != 1 || dig(services[0], "name") != "tenant-postgres-1-pooler" || dig(services[0], "port") != 5432 {
		t.Errorf("services = %v, want tenant-postgres-1-pooler:5432", services)
	}
	// Passthrough keeps TLS end to end. Terminated at Traefik, the session would reach
	// PgBouncer in plaintext, which it refuses (client_tls_sslmode=require).
	if got := dig(route, "spec", "tls", "passthrough"); got != true {
		t.Errorf("tls.passthrough = %v, want true", got)
	}
}

func TestStaging_TenantPoolerPresentsThePublicCertificateAndRequiresTLS(t *testing.T) {
	pooler := renderedObject(t, renderStagingTenantPostgres(t), "Pooler", "tenant-postgres-1-pooler")
	if pooler == nil {
		t.Fatal("tenant-postgres-1 renders no Pooler")
	}
	if got := dig(pooler, "spec", "pgbouncer", "clientTLSSecret", "name"); got != "tenant-postgres-public-tls" {
		t.Errorf("pgbouncer.clientTLSSecret = %v, want tenant-postgres-public-tls", got)
	}
	params, _ := dig(pooler, "spec", "pgbouncer", "parameters").(map[string]any)
	// client_login_timeout: a client that opens a connection and never finishes the TLS
	// handshake and login holds a slot for 60 seconds by PgBouncer's default; on a public
	// port that is how an idle flood exhausts max_client_conn.
	for name, want := range map[string]string{"client_tls_sslmode": "require", "client_login_timeout": "10"} {
		if got := params[name]; got != want {
			t.Errorf("pgbouncer %s = %v, want %s", name, got, want)
		}
	}
}

func TestStaging_TenantPoolerAdmitsTraefik(t *testing.T) {
	policy := renderedObject(t, renderStagingTenantPostgres(t), "NetworkPolicy", "tenant-postgres-1-pooler")
	if policy == nil {
		t.Fatal("tenant-postgres-1 renders no NetworkPolicy for its pooler")
	}
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		for _, peer := range asSlice(dig(rule, "from")) {
			if dig(peer, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "traefik" {
				continue
			}
			for _, port := range asSlice(dig(rule, "ports")) {
				if dig(port, "port") == 5432 {
					return
				}
			}
		}
	}
	t.Error("the pooler's NetworkPolicy does not admit the traefik namespace on 5432")
}

func TestStaging_TraefikOpensThePostgresEntryPointOnAFixedNodePort(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "traefik", stagingOutputs...)
	port, _ := dig(values, "ports", "postgres").(map[string]any)
	if port == nil {
		t.Fatal("the traefik release declares no postgres entry point")
	}
	for field, want := range map[string]any{"port": 5432, "exposedPort": 5432, "nodePort": 30543, "protocol": "TCP"} {
		if got := port[field]; got != want {
			t.Errorf("ports.postgres.%s = %v, want %v", field, got, want)
		}
	}
	if got := dig(port, "expose", "default"); got != true {
		t.Errorf("ports.postgres.expose.default = %v, want true", got)
	}
}
