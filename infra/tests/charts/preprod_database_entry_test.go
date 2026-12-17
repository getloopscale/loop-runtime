// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// Preprod's entry to customer databases. Customers connect from the internet through a public
// network load balancer, and apps on the cells through an internal one at fixed addresses in
// the ranges infra-live reserves in each private subnet (10.50.143.240/28 and
// 10.50.159.240/28). Both send TCP 5432 to loopdatabases-proxy with a PROXY v2 header; the
// proxy terminates TLS with a Let's Encrypt certificate cert-manager issues by DNS-01 on
// Cloudflare, applies each database's network access and hands the session to the pooler.
// infra-live writes *.db.preprod.getloopscale.app to the public balancer in Cloudflare and to
// the internal one in the VPC's private zone, finding each by its loopscale:edge tag.

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

const (
	preprodDatabaseHost = "db.preprod.getloopscale.app"
	preprodDatabaseTLS  = "tenant-postgres-public-tls"
)

// Where traffic to the proxy may come from: the public balancer's nodes, which sit in the
// public subnets, and the internal balancer's fixed addresses.
var (
	preprodPublicSubnets       = []string{"10.50.0.0/20", "10.50.16.0/20"}
	preprodDatabaseReservation = []string{"10.50.143.240/28", "10.50.159.240/28"}
)

func preprodProxyRender(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loopdatabases-proxy", "infra/helm/loopdatabases-proxy", preprodOutputs...)
}

func preprodProxyObject(t *testing.T, rendered, kind, name string) map[string]any {
	t.Helper()
	object := renderedObject(t, rendered, kind, name)
	if object == nil {
		t.Fatalf("preprod's loopdatabases-proxy release renders no %s %s", kind, name)
	}
	return object
}

func annotationsOf(object map[string]any) map[string]any {
	annotations, _ := dig(object, "metadata", "annotations").(map[string]any)
	return annotations
}

// wantAnnotations fails for each annotation the object lacks or holds another value in.
func wantAnnotations(t *testing.T, what string, object map[string]any, want map[string]string) {
	t.Helper()
	got := annotationsOf(object)
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s: %s = %v, want %q", what, key, got[key], value)
		}
	}
}

// servicePorts returns the ports a Service listens on.
func servicePorts(service map[string]any) []int {
	var ports []int
	list, _ := dig(service, "spec", "ports").([]any)
	for _, p := range list {
		if port, ok := dig(p, "port").(int); ok {
			ports = append(ports, port)
		}
	}
	return ports
}

// Both balancers are network load balancers of the AWS Load Balancer Controller that send TCP
// to the pods with a PROXY v2 header, check /readyz on the health port and spread across both
// zones. The client's own address reaches the proxy only in that header: the balancer connects
// from its own address, which is what the proxy trusts.
var preprodDatabaseBalancer = map[string]string{
	"service.beta.kubernetes.io/aws-load-balancer-type":                    "external",
	"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type":         "ip",
	"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol":          "*",
	"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port":        "8081",
	"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol":    "HTTP",
	"service.beta.kubernetes.io/aws-load-balancer-healthcheck-path":        "/readyz",
	"service.beta.kubernetes.io/aws-load-balancer-attributes":              "load_balancing.cross_zone.enabled=true",
	"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": "preserve_client_ip.enabled=false",
}

func TestPreprodDatabaseProxyHasAPublicLoadBalancer(t *testing.T) {
	service := preprodProxyObject(t, preprodProxyRender(t), "Service", "loopdatabases-proxy")
	if got := dig(service, "spec", "type"); got != "LoadBalancer" {
		t.Errorf("type = %v, want LoadBalancer", got)
	}
	if got := dig(service, "spec", "loadBalancerClass"); got != "service.k8s.aws/nlb" {
		t.Errorf("loadBalancerClass = %v, want service.k8s.aws/nlb", got)
	}
	want := map[string]string{
		"service.beta.kubernetes.io/aws-load-balancer-scheme":                   "internet-facing",
		"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "loopscale:edge=databases",
	}
	for key, value := range preprodDatabaseBalancer {
		want[key] = value
	}
	wantAnnotations(t, "the public Service", service, want)
	if got := servicePorts(service); !slices.Equal(got, []int{5432}) {
		t.Errorf("the public Service listens on %v, want 5432 alone", got)
	}
}

func TestPreprodDatabaseProxyHasAnInternalLoadBalancerOnTheReservedAddresses(t *testing.T) {
	service := preprodProxyObject(t, preprodProxyRender(t), "Service", "loopdatabases-proxy-internal")
	if got := dig(service, "spec", "type"); got != "LoadBalancer" {
		t.Errorf("type = %v, want LoadBalancer", got)
	}
	want := map[string]string{
		"service.beta.kubernetes.io/aws-load-balancer-scheme":                   "internal",
		"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "loopscale:edge=databases-internal",
	}
	for key, value := range preprodDatabaseBalancer {
		want[key] = value
	}
	wantAnnotations(t, "the internal Service", service, want)
	if got := servicePorts(service); !slices.Equal(got, []int{5432}) {
		t.Errorf("the internal Service listens on %v, want 5432 alone", got)
	}

	// One address in each reservation, the first four and the last address of a subnet being
	// AWS's: the cells' NetworkPolicies open these ranges alone.
	raw, _ := annotationsOf(service)["service.beta.kubernetes.io/aws-load-balancer-private-ipv4-addresses"].(string)
	addresses := strings.Split(raw, ",")
	if len(addresses) != len(preprodDatabaseReservation) {
		t.Fatalf("private-ipv4-addresses = %q, want one address in each of %v", raw, preprodDatabaseReservation)
	}
	for i, reservation := range preprodDatabaseReservation {
		address, err := netip.ParseAddr(strings.TrimSpace(addresses[i]))
		if err != nil {
			t.Fatalf("private-ipv4-addresses[%d] = %q: %v", i, addresses[i], err)
		}
		if !netip.MustParsePrefix(reservation).Contains(address) || address.As4()[3] == 255 {
			t.Errorf("private-ipv4-addresses[%d] = %s, want an address of %s that AWS does not keep", i, address, reservation)
		}
	}
}

// The proxy believes a PROXY header only from the two balancers, and its pods take traffic on
// 5432 and the health port from them alone.
func TestPreprodDatabaseProxyAdmitsOnlyItsBalancers(t *testing.T) {
	rendered := preprodProxyRender(t)
	balancers := append(slices.Clone(preprodPublicSubnets), preprodDatabaseReservation...)

	deployment := preprodProxyObject(t, rendered, "Deployment", "loopdatabases-proxy")
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	var peers string
	for _, c := range containers {
		env, _ := dig(c, "env").([]any)
		for _, e := range env {
			if dig(e, "name") == "LOOPDATABASES_PROXY_TRUSTED_PEERS" {
				peers, _ = dig(e, "value").(string)
			}
		}
	}
	if peers != strings.Join(balancers, ",") {
		t.Errorf("LOOPDATABASES_PROXY_TRUSTED_PEERS = %q, want %q", peers, strings.Join(balancers, ","))
	}

	policy := preprodProxyObject(t, rendered, "NetworkPolicy", "loopdatabases-proxy")
	if got := dig(policy, "spec", "podSelector", "matchLabels", "app.kubernetes.io/name"); got != "loopdatabases-proxy" {
		t.Errorf("the NetworkPolicy selects %v, want the proxy's pods", got)
	}
	ingress, _ := dig(policy, "spec", "ingress").([]any)
	if len(ingress) != 1 {
		t.Fatalf("the NetworkPolicy has %d ingress rules, want one: %v", len(ingress), ingress)
	}
	var sources []string
	from, _ := dig(ingress[0], "from").([]any)
	for _, peer := range from {
		cidr, _ := dig(peer, "ipBlock", "cidr").(string)
		if cidr == "" || dig(peer, "ipBlock", "except") != nil || len(peer.(map[string]any)) != 1 {
			t.Errorf("the NetworkPolicy admits %v, want an address range of a balancer", peer)
		}
		sources = append(sources, cidr)
	}
	if !slices.Equal(sources, balancers) {
		t.Errorf("the NetworkPolicy admits %v, want %v", sources, balancers)
	}
	var ports []int
	list, _ := dig(ingress[0], "ports").([]any)
	for _, p := range list {
		if port, ok := dig(p, "port").(int); ok {
			ports = append(ports, port)
		}
	}
	if !slices.Equal(ports, []int{5432, 8081}) {
		t.Errorf("the NetworkPolicy opens %v, want 5432 and 8081", ports)
	}
}

// cert-manager issues *.db.preprod.getloopscale.app and the shared host from Let's Encrypt by
// DNS-01 on Cloudflare, with the token infra-live's preprod-secrets.sh stores.
func TestPreprodDatabaseCertificateIsIssuedByDNS01(t *testing.T) {
	rendered := preprodProxyRender(t)

	certificate := preprodProxyObject(t, rendered, "Certificate", preprodDatabaseTLS)
	if got := dig(certificate, "spec", "secretName"); got != preprodDatabaseTLS {
		t.Errorf("secretName = %v, want %s, the Secret the proxy and the pooler present", got, preprodDatabaseTLS)
	}
	var names []string
	list, _ := dig(certificate, "spec", "dnsNames").([]any)
	for _, n := range list {
		names = append(names, n.(string))
	}
	if !slices.Equal(names, []string{preprodDatabaseHost, "*." + preprodDatabaseHost}) {
		t.Errorf("dnsNames = %v, want the shared host and every database's", names)
	}
	issuerName, _ := dig(certificate, "spec", "issuerRef", "name").(string)
	if dig(certificate, "spec", "issuerRef", "kind") != "ClusterIssuer" || issuerName == "" {
		t.Fatalf("issuerRef = %v, want a ClusterIssuer", dig(certificate, "spec", "issuerRef"))
	}

	issuer := preprodProxyObject(t, rendered, "ClusterIssuer", issuerName)
	if got := dig(issuer, "spec", "acme", "server"); got != "https://acme-v02.api.letsencrypt.org/directory" {
		t.Errorf("ACME server = %v, want Let's Encrypt's production directory", got)
	}
	solvers, _ := dig(issuer, "spec", "acme", "solvers").([]any)
	if len(solvers) != 1 {
		t.Fatalf("the ClusterIssuer has %d solvers, want one", len(solvers))
	}
	token := dig(solvers[0], "dns01", "cloudflare", "apiTokenSecretRef")
	tokenName, _ := dig(token, "name").(string)
	if tokenName == "" || dig(token, "key") != "api-token" {
		t.Errorf("the solver's token is %v, want the key api-token of a Secret", token)
	}
	// The issuer answers for the database names alone, though the token edits the whole zone.
	zones, _ := dig(solvers[0], "selector", "dnsZones").([]any)
	if len(zones) != 1 || zones[0] != preprodDatabaseHost {
		t.Errorf("the solver serves %v, want %s alone", zones, preprodDatabaseHost)
	}

	// A ClusterIssuer reads its Secrets in cert-manager's namespace.
	secret := preprodProxyObject(t, rendered, "ExternalSecret", tokenName)
	if got := dig(secret, "metadata", "namespace"); got != "cert-manager" {
		t.Errorf("the token's ExternalSecret is in %v, want cert-manager", got)
	}
	data, _ := dig(secret, "spec", "data").([]any)
	if len(data) != 1 || dig(data[0], "secretKey") != "api-token" ||
		dig(data[0], "remoteRef", "key") != "loop-runtime/preprod/cert-manager-dns-token" ||
		dig(data[0], "remoteRef", "property") != "api-token" {
		t.Errorf("the token's ExternalSecret reads %v, want api-token of loop-runtime/preprod/cert-manager-dns-token", data)
	}
	if got := dig(secret, "spec", "secretStoreRef", "name"); got != "aws-secrets-manager" {
		t.Errorf("the token's ExternalSecret reads the store %v, want aws-secrets-manager", got)
	}
}

// Inside the VPC the private zone db.preprod.getloopscale.app answers for the database names,
// and has no _acme-challenge record. cert-manager would look for the Cloudflare zone and check
// the challenge there, never find either and never issue: it asks public resolvers instead.
func TestPreprodCertManagerChecksDNS01ThroughPublicResolvers(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "cert-manager", preprodOutputs...)
	var args []string
	list, _ := values["extraArgs"].([]any)
	for _, a := range list {
		args = append(args, a.(string))
	}
	for _, want := range []string{"--dns01-recursive-nameservers-only", "--dns01-recursive-nameservers=1.1.1.1:53,8.8.8.8:53"} {
		if !slices.Contains(args, want) {
			t.Errorf("cert-manager runs with %v, want %s", args, want)
		}
	}
}

// The pooler takes connections from the proxy, presents the same certificate, and has no
// Traefik route: preprod's Traefik opens no PostgreSQL entry point.
func TestPreprodPoolerAdmitsTheProxyAndHasNoTraefikRoute(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "tenant-postgres-1", "infra/helm/platform-postgres", preprodOutputs...)
	policy := renderedObject(t, rendered, "NetworkPolicy", "tenant-postgres-1-pooler")
	if policy == nil {
		t.Fatal("tenant-postgres-1 renders no NetworkPolicy tenant-postgres-1-pooler")
	}
	admitted := false
	ingress, _ := dig(policy, "spec", "ingress").([]any)
	for _, rule := range ingress {
		from, _ := dig(rule, "from").([]any)
		for _, peer := range from {
			if dig(peer, "podSelector", "matchLabels", "app.kubernetes.io/name") == "loopdatabases-proxy" && dig(peer, "namespaceSelector") == nil {
				admitted = true
			}
		}
	}
	if !admitted {
		t.Errorf("the pooler does not admit loopdatabases-proxy: %v", ingress)
	}
	pooler := renderedObject(t, rendered, "Pooler", "tenant-postgres-1-pooler")
	if got := dig(pooler, "spec", "pgbouncer", "clientTLSSecret", "name"); got != preprodDatabaseTLS {
		t.Errorf("the pooler presents %v, want %s", got, preprodDatabaseTLS)
	}
	if routes := renderedObjectsOfKind(t, rendered, "IngressRouteTCP"); len(routes) != 0 {
		t.Errorf("tenant-postgres-1 renders %d Traefik routes on an entry point preprod does not open", len(routes))
	}

	proxy := preprodProxyRender(t)
	deployment := preprodProxyObject(t, proxy, "Deployment", "loopdatabases-proxy")
	if !strings.Contains(proxy, `\"servername\":\"`+preprodDatabaseHost+`\"`) {
		t.Errorf("the proxy does not check the pooler's certificate against %s:\n%v", preprodDatabaseHost, deployment)
	}
}

// Staging keeps its entry: HAProxy on the host sends to the proxy's node ports, and lego issues
// the certificate there.
func TestStagingDatabaseProxyKeepsItsNodePorts(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopdatabases-proxy", "infra/helm/loopdatabases-proxy", stagingOutputs...)
	service := renderedObject(t, rendered, "Service", "loopdatabases-proxy")
	if service == nil || dig(service, "spec", "type") != "NodePort" {
		t.Fatalf("staging's proxy Service is %v, want NodePort", dig(service, "spec", "type"))
	}
	for _, kind := range []string{"Certificate", "ClusterIssuer"} {
		if objects := renderedObjectsOfKind(t, rendered, kind); len(objects) != 0 {
			t.Errorf("staging renders a %s; its certificate comes from lego on the host", kind)
		}
	}
	if renderedObject(t, rendered, "Service", "loopdatabases-proxy-internal") != nil {
		t.Error("staging renders an internal Service for the proxy")
	}
}

// The operators that write the tenant namespaces' egress policy let apps reach the internal
// balancer's reserved ranges on 5432, and no public entry: on the cells the database names
// resolve to the internal balancer.
func TestPreprodTenantAppsReachTheInternalDatabaseEntry(t *testing.T) {
	for _, release := range []struct{ name, chart string }{
		{"loop-runtime-tenant-operator", "charts/loop-runtime-tenant-operator"},
		{"loop-runtime-preview-operator", "charts/loop-runtime-preview-operator"},
	} {
		t.Run(release.name, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", release.name, release.chart, preprodOutputs...)
			config := renderedObject(t, rendered, "ConfigMap", release.name)
			if config == nil {
				t.Fatalf("%s renders no ConfigMap %s", release.name, release.name)
			}
			if got := dig(config, "data", "TENANT_DATABASE_INTERNAL_CIDRS"); got != strings.Join(preprodDatabaseReservation, ",") {
				t.Errorf("TENANT_DATABASE_INTERNAL_CIDRS = %v, want %s", got, strings.Join(preprodDatabaseReservation, ","))
			}
			if got := dig(config, "data", "TENANT_DATABASE_EGRESS_CIDRS"); got != "" {
				t.Errorf("TENANT_DATABASE_EGRESS_CIDRS = %v, want none", got)
			}
		})
	}
}
