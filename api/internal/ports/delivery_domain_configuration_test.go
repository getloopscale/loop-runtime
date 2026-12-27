// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"errors"
	"testing"
)

func TestTheCanonicalDomainConfigurationIsSortedByAppAndHost(t *testing.T) {
	got, err := CanonicalDomainConfiguration([]byte(`{"domains": [
		{"app": "web", "host": "b.example.com", "certificate_source": "cert_manager"},
		{"app": "api", "host": "z.example.com", "certificate_source": "cloudflare_edge"},
		{"app": "web", "host": "a.example.com", "certificate_source": "cert_manager"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"domains":[{"app":"api","host":"z.example.com","certificate_source":"cloudflare_edge"},` +
		`{"app":"web","host":"a.example.com","certificate_source":"cert_manager"},` +
		`{"app":"web","host":"b.example.com","certificate_source":"cert_manager"}]}`
	if string(got) != want {
		t.Fatalf("canonical = %s\nwant %s", got, want)
	}
	again, err := CanonicalDomainConfiguration(got)
	if err != nil || string(again) != want {
		t.Fatalf("the canonical form again = %s, %v, want it unchanged", again, err)
	}
	if empty, err := CanonicalDomainConfiguration([]byte(`{"domains":[]}`)); err != nil || string(empty) != `{"domains":[]}` {
		t.Fatalf("an empty list = %s, %v, want it kept: it removes every domain", empty, err)
	}
}

func TestADomainConfigurationOutsideTheContractIsRefused(t *testing.T) {
	cases := map[string]struct {
		raw  string
		want error
	}{
		"no app":             {`{"domains":[{"host":"a.example.com","certificate_source":"cert_manager"}]}`, ErrDeliveryInvalidDomainConfiguration},
		"no host":            {`{"domains":[{"app":"web","certificate_source":"cert_manager"}]}`, ErrDeliveryInvalidDomainConfiguration},
		"upper-case host":    {`{"domains":[{"app":"web","host":"A.example.com","certificate_source":"cert_manager"}]}`, ErrDeliveryInvalidDomainConfiguration},
		"unknown source":     {`{"domains":[{"app":"web","host":"a.example.com","certificate_source":"letsencrypt"}]}`, ErrDeliveryInvalidDomainConfiguration},
		"certificate data":   {`{"domains":[{"app":"web","host":"a.example.com","certificate_source":"cert_manager","certificate":"-----BEGIN"}]}`, ErrDeliveryInvalidDomainConfiguration},
		"no list":            {`{"hosts":[]}`, ErrDeliveryInvalidDomainConfiguration},
		"duplicate host":     {`{"domains":[{"app":"web","host":"a.example.com","certificate_source":"cert_manager"},{"app":"api","host":"a.example.com","certificate_source":"cert_manager"}]}`, ErrDeliveryDuplicateDomain},
		"duplicate app/host": {`{"domains":[{"app":"web","host":"a.example.com","certificate_source":"cert_manager"},{"app":"web","host":"a.example.com","certificate_source":"cloudflare_edge"}]}`, ErrDeliveryDuplicateDomain},
	}
	for name, c := range cases {
		if _, err := CanonicalDomainConfiguration([]byte(c.raw)); !errors.Is(err, c.want) || !errors.Is(err, ErrDeliveryInvalidRequest) {
			t.Errorf("%s: %v, want %v, an invalid request", name, err, c.want)
		}
	}
}
