// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainsadapter

import (
	"context"
	"errors"
	"net"
	"testing"
)

type fakeTXTResolver struct {
	records  []string
	err      error
	lastName string
}

func (r *fakeTXTResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	r.lastName = name
	return r.records, r.err
}

func TestDNSTXTVerifier_FindsThePublishedToken(t *testing.T) {
	r := &fakeTXTResolver{records: []string{"other", "tok-123"}}
	ok, err := (&DNSTXTVerifier{Resolver: r}).VerifyTXT(context.Background(), "api.acme.com", "tok-123")
	if err != nil || !ok {
		t.Fatalf("got (%v, %v), want (true, nil)", ok, err)
	}
	if r.lastName != "_loopscale-verify.api.acme.com" {
		t.Errorf("looked up %q, want _loopscale-verify.api.acme.com", r.lastName)
	}
}

func TestDNSTXTVerifier_AbsentRecordIsNotVerifiedWithoutError(t *testing.T) {
	r := &fakeTXTResolver{err: &net.DNSError{Err: "no such host", IsNotFound: true}}
	ok, err := (&DNSTXTVerifier{Resolver: r}).VerifyTXT(context.Background(), "api.acme.com", "tok")
	if err != nil || ok {
		t.Fatalf("got (%v, %v), want (false, nil)", ok, err)
	}
}

func TestDNSTXTVerifier_LookupFailureIsAnError(t *testing.T) {
	r := &fakeTXTResolver{err: &net.DNSError{Err: "timeout", IsTimeout: true}}
	if _, err := (&DNSTXTVerifier{Resolver: r}).VerifyTXT(context.Background(), "api.acme.com", "tok"); err == nil {
		t.Fatal("a DNS timeout must be reported, not read as an absent record")
	}
}

func TestDNSTXTVerifier_WrongTokenIsNotVerified(t *testing.T) {
	r := &fakeTXTResolver{records: []string{"someone-else"}}
	ok, err := (&DNSTXTVerifier{Resolver: r}).VerifyTXT(context.Background(), "api.acme.com", "tok")
	if err != nil || ok {
		t.Fatalf("got (%v, %v), want (false, nil)", ok, err)
	}
}

func TestIsDNSNotFound_PlainNoSuchHostError(t *testing.T) {
	if !isDNSNotFound(errors.New("lookup failed: no such host")) {
		t.Error("a 'no such host' error means the record is absent")
	}
	if isDNSNotFound(errors.New("connection refused")) {
		t.Error("an unrelated error is not an absent record")
	}
}

// A customer who clicks Verify before creating the record leaves "no such name"
// in the recursive resolver's cache for as long as the zone's SOA says, thirty
// minutes on some providers. The record was published and Verify kept answering
// "not found". The name servers of the zone answer with what is published now.
func TestDNSTXTVerifier_AsksTheZoneWhenTheResolverStillSaysNotFound(t *testing.T) {
	stale := &fakeTXTResolver{err: &net.DNSError{Err: "no such host", IsNotFound: true}}
	var asked string
	v := &DNSTXTVerifier{Resolver: stale, Authoritative: func(_ context.Context, name string) ([]string, error) {
		asked = name
		return []string{"tok-123"}, nil
	}}
	ok, err := v.VerifyTXT(context.Background(), "api.acme.com", "tok-123")
	if err != nil || !ok {
		t.Fatalf("VerifyTXT = %v, %v; the zone publishes the token", ok, err)
	}
	if asked != "_loopscale-verify.api.acme.com" {
		t.Errorf("asked the zone for %q", asked)
	}
}

func TestDNSTXTVerifier_DoesNotAskTheZoneWhenTheResolverAlreadyHasTheToken(t *testing.T) {
	called := false
	v := &DNSTXTVerifier{Resolver: &fakeTXTResolver{records: []string{"tok"}}, Authoritative: func(context.Context, string) ([]string, error) {
		called = true
		return nil, nil
	}}
	if ok, err := v.VerifyTXT(context.Background(), "api.acme.com", "tok"); err != nil || !ok {
		t.Fatalf("VerifyTXT = %v, %v", ok, err)
	}
	if called {
		t.Error("the zone was asked although the resolver had the token")
	}
}

// The zone not answering must not turn "not found" into an error, or into a
// verified domain.
func TestDNSTXTVerifier_AZoneThatDoesNotAnswerLeavesTheResolversVerdict(t *testing.T) {
	notFound := &fakeTXTResolver{err: &net.DNSError{Err: "no such host", IsNotFound: true}}
	v := &DNSTXTVerifier{Resolver: notFound, Authoritative: func(context.Context, string) ([]string, error) {
		return nil, errors.New("dial udp: i/o timeout")
	}}
	if ok, err := v.VerifyTXT(context.Background(), "api.acme.com", "tok"); ok || err != nil {
		t.Fatalf("VerifyTXT = %v, %v; want not verified and no error", ok, err)
	}
	wrong := &DNSTXTVerifier{Resolver: notFound, Authoritative: func(context.Context, string) ([]string, error) {
		return []string{"someone-else"}, nil
	}}
	if ok, _ := wrong.VerifyTXT(context.Background(), "api.acme.com", "tok"); ok {
		t.Fatal("a different token at the zone verified the domain")
	}
}

func TestParentZones_WalksFromTheNameToItsRegistrableParent(t *testing.T) {
	got := parentZones("_loopscale-verify.api.acme.com")
	want := []string{"_loopscale-verify.api.acme.com", "api.acme.com", "acme.com"}
	if len(got) != len(want) {
		t.Fatalf("parentZones = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parentZones = %v, want %v", got, want)
		}
	}
}
