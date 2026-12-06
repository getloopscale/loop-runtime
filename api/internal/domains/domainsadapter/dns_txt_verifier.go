// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainsadapter

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/domains"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
)

// txtResolver is the one DNS call DNSTXTVerifier makes; *net.Resolver has it.
type txtResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// DNSTXTVerifier implements domains.DomainVerifier with a DNS TXT lookup of
// _loopscale-verify.{domain}. A nil Resolver uses net.DefaultResolver.
type DNSTXTVerifier struct {
	Resolver txtResolver
	// Authoritative reads the TXT records of a name from the name servers of
	// its zone. It is asked only when Resolver does not have the token: a
	// recursive resolver keeps "no such name" for as long as the zone's SOA
	// says, so a record published after a first Verify stayed invisible. Nil
	// skips the second look.
	Authoritative func(ctx context.Context, name string) ([]string, error)
}

// VerifyTXT reports whether the expected token is published at
// _loopscale-verify.{domain}. A record that does not exist is (false, nil); any
// other lookup failure is an error.
func (v *DNSTXTVerifier) VerifyTXT(ctx context.Context, domain, expectedToken string) (bool, error) {
	resolver := v.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	txtName := domains.VerificationTXTName(domain)
	records, err := resolver.LookupTXT(ctx, txtName)
	if err == nil && hasToken(records, expectedToken) {
		return true, nil
	}
	if v.Authoritative != nil {
		// The zone not answering changes nothing: the resolver's verdict stands.
		if published, zoneErr := v.Authoritative(ctx, txtName); zoneErr == nil && hasToken(published, expectedToken) {
			return true, nil
		}
	}
	if err != nil && !isDNSNotFound(err) {
		return false, fmt.Errorf("DNS lookup for %s: %w", txtName, err)
	}
	return false, nil
}

func hasToken(records []string, expectedToken string) bool {
	for _, record := range records {
		if record == expectedToken {
			return true
		}
	}
	return false
}

// authoritativeLookupTimeout bounds the second look: Verify answers a person
// waiting on a button.
const authoritativeLookupTimeout = 4 * time.Second

// AuthoritativeTXT reads the TXT records of name from the name servers of the
// zone that holds it, found by walking up the name until one has NS records.
func AuthoritativeTXT(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, authoritativeLookupTimeout)
	defer cancel()
	var servers []*net.NS
	for _, zone := range parentZones(name) {
		if ns, err := net.DefaultResolver.LookupNS(ctx, zone); err == nil && len(ns) > 0 {
			servers = ns
			break
		}
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("no name servers found for %s", name)
	}
	var lastErr error
	for _, ns := range servers {
		host := strings.TrimSuffix(ns.Host, ".")
		zone := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(host, "53"))
		}}
		records, err := zone.LookupTXT(ctx, name)
		if err == nil {
			return records, nil
		}
		if isDNSNotFound(err) {
			return nil, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("name servers of %s: %w", name, lastErr)
}

// parentZones lists name and each parent of it down to two labels, the
// candidates for the zone that holds it.
func parentZones(name string) []string {
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	zones := make([]string, 0, len(labels))
	for i := 0; i+2 <= len(labels); i++ {
		zones = append(zones, strings.Join(labels[i:], "."))
	}
	return zones
}

// isDNSNotFound reports whether a lookup error means the record does not exist.
func isDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsNotFound
	}
	return strings.Contains(err.Error(), "no such host")
}

var _ domainshttp.DomainVerifier = (*DNSTXTVerifier)(nil)
