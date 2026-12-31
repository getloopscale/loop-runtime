// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// The configuration of a domain change (DeliveryOperationDomain): the whole list of custom
// domains of the environment, each routed to one app, in canonical order. The outbox records
// it as asked and never reads it; the request refuses a list that is not canonical, so the
// request digest a caller computes from CanonicalDomainConfiguration is the digest of what is
// recorded. No certificate material is carried: CertificateSource names where the
// certificate comes from.

// DomainCertificateSource is where a custom domain's certificate comes from. It is an enum,
// not a flag, so a new source is a new value and not a break of the contract.
type DomainCertificateSource string

const (
	// DomainCertificateCertManager: cert-manager issues the certificate in the cell.
	DomainCertificateCertManager DomainCertificateSource = "cert_manager"
	// DomainCertificateCloudflareEdge: Cloudflare's edge terminates TLS for the host.
	DomainCertificateCloudflareEdge DomainCertificateSource = "cloudflare_edge"
)

var domainCertificateSources = map[DomainCertificateSource]bool{
	DomainCertificateCertManager: true, DomainCertificateCloudflareEdge: true,
}

// DomainEntry routes one host to one app of the environment's release.
type DomainEntry struct {
	App               string                  `json:"app"`
	Host              string                  `json:"host"`
	CertificateSource DomainCertificateSource `json:"certificate_source"`
}

// DomainConfiguration is the configuration of a domain change. An empty list removes every
// custom domain.
type DomainConfiguration struct {
	Domains []DomainEntry `json:"domains"`
}

var (
	// ErrDeliveryInvalidDomainConfiguration is returned for a domain configuration that is
	// not the contract above: an unknown field, an entry with no app or host, or a
	// certificate source outside the enum.
	ErrDeliveryInvalidDomainConfiguration = fmt.Errorf("invalid domain configuration: %w", ErrDeliveryInvalidRequest)
	// ErrDeliveryDuplicateDomain is returned for a host listed twice: the API does not
	// choose one of them.
	ErrDeliveryDuplicateDomain = fmt.Errorf("a host is listed twice in the domain configuration: %w", ErrDeliveryInvalidRequest)
	// ErrDeliveryDomainConfigurationNotCanonical is returned by the request for a domain
	// configuration that is valid but not in the form CanonicalDomainConfiguration gives.
	ErrDeliveryDomainConfigurationNotCanonical = fmt.Errorf("the domain configuration is not canonical: %w", ErrDeliveryInvalidRequest)
	// ErrDeliveryDomainAppNotInRelease marks a render a DeliveryRenderer refuses because a
	// domain routes to an app the release does not have: the starting operation fails with
	// MANIFEST_RENDER_FAILED and this cause.
	ErrDeliveryDomainAppNotInRelease = fmt.Errorf("a domain routes to an app the release does not have: %w", ErrDeliveryRenderRefused)
)

// maxDomainHostBytes is the longest DNS name.
const maxDomainHostBytes = 253

// CanonicalDomainConfiguration checks raw against the domain contract and returns its
// canonical form: the entries sorted by (app, host), with no other field and no space. A
// caller computes the request digest from these bytes and asks with them.
func CanonicalDomainConfiguration(raw []byte) ([]byte, error) {
	var c DomainConfiguration
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDeliveryInvalidDomainConfiguration, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: more than one JSON value", ErrDeliveryInvalidDomainConfiguration)
	}
	if c.Domains == nil {
		return nil, fmt.Errorf("%w: no domains list", ErrDeliveryInvalidDomainConfiguration)
	}
	hosts := make(map[string]bool, len(c.Domains))
	for i, d := range c.Domains {
		switch {
		case d.App == "":
			return nil, fmt.Errorf("%w: entry %d has no app", ErrDeliveryInvalidDomainConfiguration, i)
		case d.Host == "" || len(d.Host) > maxDomainHostBytes || d.Host != strings.ToLower(d.Host) ||
			strings.ContainsAny(d.Host, " /:") || strings.HasSuffix(d.Host, "."):
			return nil, fmt.Errorf("%w: entry %d: host %q is not a lower-case DNS name", ErrDeliveryInvalidDomainConfiguration, i, d.Host)
		case !domainCertificateSources[d.CertificateSource]:
			return nil, fmt.Errorf("%w: entry %d: certificate source %q is not cert_manager or cloudflare_edge",
				ErrDeliveryInvalidDomainConfiguration, i, d.CertificateSource)
		case hosts[d.Host]:
			return nil, fmt.Errorf("%w: %s", ErrDeliveryDuplicateDomain, d.Host)
		}
		hosts[d.Host] = true
	}
	sort.Slice(c.Domains, func(i, j int) bool {
		a, b := c.Domains[i], c.Domains[j]
		return a.App < b.App || (a.App == b.App && a.Host < b.Host)
	})
	return json.Marshal(c)
}

// checkDomainConfiguration refuses a domain configuration that is invalid or not canonical.
func checkDomainConfiguration(raw []byte) error {
	canonical, err := CanonicalDomainConfiguration(raw)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, raw) {
		return ErrDeliveryDomainConfigurationNotCanonical
	}
	return nil
}

// CheckOperationConfiguration checks the configuration of a change of configuration against
// its kind's contract: the domain list, the scale of one app, or the pause or resume.
func CheckOperationConfiguration(kind DeliveryOperationKind, raw []byte) error {
	switch kind {
	case DeliveryOperationDomain:
		return checkDomainConfiguration(raw)
	case DeliveryOperationScale:
		return checkScaleConfiguration(raw)
	case DeliveryOperationPause, DeliveryOperationResume:
		return checkPauseConfiguration(kind, raw)
	}
	return fmt.Errorf("%w: kind %q carries no configuration", ErrDeliveryInvalidRequest, kind)
}
