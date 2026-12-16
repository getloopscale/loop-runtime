// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package clientip

import (
	"net"
	"net/http/httptest"
	"testing"
)

func TestResolver_IgnoresXForwardedForFromAnUntrustedPeer(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "198.51.100.7:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.99")

	got := NewResolver(nil).IP(r)

	if got.String() != "198.51.100.7" {
		t.Errorf("IP = %s, want the TCP peer 198.51.100.7: the header came from an untrusted client", got)
	}
}

// Each proxy writes its peer at the end of X-Forwarded-For. The client is the last address
// no trusted proxy has, and what stands before it is the client's own text.
func TestResolver_TakesTheAddressTheTrustedHopsForwarded(t *testing.T) {
	const (
		vpc        = "10.50.0.0/16"
		staging    = "10.40.0.0/16,100.64.0.0/16"
		cloudFront = "130.176.0.0/16"
		alice, bob = "203.0.113.50", "198.51.100.20"
	)
	paths := map[string]struct {
		trusted, peer string
		// forwarded is the header the service receives when viewer sent sent.
		forwarded func(sent, viewer string) []string
	}{
		"load balancer, node, Traefik": {vpc, "10.50.1.9:4000", func(sent, viewer string) []string {
			return []string{sent + ", " + viewer + ", 10.50.1.4"}
		}},
		"CloudFront, load balancer, node, Traefik": {vpc + "," + cloudFront, "10.50.1.9:4000", func(sent, viewer string) []string {
			return []string{sent + ", " + viewer + ", 130.176.8.1, 10.50.1.4"}
		}},
		"custom domain fleet, load balancer, node, Traefik": {vpc + ",192.0.2.10/32", "10.50.1.9:4000", func(_, viewer string) []string {
			return []string{viewer + ", 192.0.2.10, 10.50.1.4"}
		}},
		"staging's Caddy, node, Traefik": {staging, "100.64.1.18:4000", func(_, viewer string) []string {
			return []string{viewer + ", 10.40.128.13"}
		}},
		"staging's Caddy, pod gateway, Traefik": {staging, "100.64.1.18:4000", func(_, viewer string) []string {
			return []string{viewer + ", 100.64.1.1"}
		}},
		"loop-console": {vpc, "10.50.2.7:4000", func(_, viewer string) []string { return []string{viewer} }},
		"a hop that adds a header line of its own": {vpc, "10.50.1.9:4000", func(sent, viewer string) []string {
			return []string{sent, viewer}
		}},
		"no proxy at all": {"", "", func(sent, _ string) []string { return []string{sent} }},
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			resolver := NewResolver(ParseTrustedProxyCIDRs(path.trusted))
			for _, viewer := range []string{alice, bob} {
				for _, sent := range []string{"192.0.2.77", "10.50.0.1", "not-an-ip", "192.0.2.1, 192.0.2.2"} {
					r := httptest.NewRequest("GET", "/", nil)
					if r.RemoteAddr = path.peer; path.peer == "" {
						r.RemoteAddr = viewer + ":4000"
					}
					r.Header["X-Forwarded-For"] = path.forwarded(sent, viewer)
					r.Header.Set("X-Real-IP", sent)
					r.Header.Set("True-Client-IP", sent)

					if got := resolver.IP(r); got.String() != viewer {
						t.Errorf("%s sent %q: counted as %s", viewer, sent, got)
					}
				}
			}
		})
	}
}

func TestResolver_WithoutTheHeaderTheConnectionIsTheClient(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.50.1.9:4000"
	if got := NewResolver(ParseTrustedProxyCIDRs("10.50.0.0/16")).IP(r); got.String() != "10.50.1.9" {
		t.Errorf("IP = %s, want the peer", got)
	}
}

// A caller inside the trusted ranges has no other address: the farthest hop is the answer,
// not the proxy next to the service, which every such caller shares.
func TestResolver_AClientInsideTheTrustedRangeKeepsItsOwnAddress(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.50.1.9:4000"
	r.Header.Set("X-Forwarded-For", "10.50.7.7, 10.50.1.4")
	if got := NewResolver(ParseTrustedProxyCIDRs("10.50.0.0/16")).IP(r); got.String() != "10.50.7.7" {
		t.Errorf("IP = %s, want 10.50.7.7", got)
	}
}

func TestResolver_FallsBackToThePeerWhenTheForwardedEntryIsNotAnIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "173.245.48.10:443"
	r.Header.Set("X-Forwarded-For", "not-an-ip")

	got := NewResolver(ParseTrustedProxyCIDRs("173.245.48.0/20")).IP(r)

	if got.String() != "173.245.48.10" {
		t.Errorf("IP = %s, want the peer 173.245.48.10", got)
	}
}

func TestParseTrustedProxyCIDRs_SkipsInvalidEntries(t *testing.T) {
	cidrs := ParseTrustedProxyCIDRs("173.245.48.0/20, 103.21.244.0/22, garbage, ")
	if len(cidrs) != 2 {
		t.Fatalf("want 2 valid CIDRs, got %d", len(cidrs))
	}
	if !cidrs[0].Contains(net.ParseIP("173.245.48.10")) {
		t.Error("first CIDR must contain 173.245.48.10")
	}
}

func TestParseTrustedProxyCIDRs_EmptyTrustsNothing(t *testing.T) {
	if got := ParseTrustedProxyCIDRs("  "); len(got) != 0 {
		t.Errorf("want no CIDRs, got %v", got)
	}
}

func TestBucketKey_KeepsIPv4Verbatim(t *testing.T) {
	if got := BucketKey(net.ParseIP("203.0.113.5")); got != "203.0.113.5" {
		t.Errorf("got %q", got)
	}
}

func TestBucketKey_CollapsesIPv6ToItsSlash64(t *testing.T) {
	if got := BucketKey(net.ParseIP("2001:db8:abcd:0::dead:beef")); got != "2001:db8:abcd::/64" {
		t.Errorf("got %q", got)
	}
}

// An IPv4-mapped IPv6 address must key as the plain IPv4 it is, or a client
// alternates encodings to hold two buckets and double its allowance.
func TestBucketKey_KeysAnIPv4MappedAddressAsPlainIPv4(t *testing.T) {
	if got := BucketKey(net.ParseIP("::ffff:203.0.113.5")); got != "203.0.113.5" {
		t.Errorf("got %q, want 203.0.113.5", got)
	}
}

func TestBucketKey_NilIsEmpty(t *testing.T) {
	if got := BucketKey(nil); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestParsePeerIP(t *testing.T) {
	cases := []struct {
		name, in, want string
		wantNil        bool
	}{
		{"ipv4 host:port", "203.0.113.5:54321", "203.0.113.5", false},
		{"ipv4 bare", "203.0.113.5", "203.0.113.5", false},
		{"ipv6 bracketed", "[2001:db8::1]:443", "2001:db8::1", false},
		{"empty", "", "", true},
		{"garbage", "not-an-ip", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parsePeerIP(c.in)
			if c.wantNil {
				if got != nil {
					t.Errorf("parsePeerIP(%q) = %v, want nil", c.in, got)
				}
				return
			}
			if got == nil || got.String() != c.want {
				t.Errorf("parsePeerIP(%q) = %v, want %s", c.in, got, c.want)
			}
		})
	}
}
